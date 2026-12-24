package events

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Workspaces answers whether a row is an ACTIVE workspace. *store.Queries is
// one.
type Workspaces interface {
	FindActiveWorkspace(ctx context.Context, id int64) (store.Workspace, error)
	GetWorkspace(ctx context.Context, id int64) (store.Workspace, error)
}

// Processes finds a technical process. *lifecycle.Processes is one.
type Processes interface {
	Find(id string) (*lifecycle.Process, bool)
}

// API is the three streams.
//
// A bound desk streams only a workspace, or a process of a workspace, of a
// repository in its project (Repositories answers that); the global stream
// carries topic names only.
type API struct {
	Hub          *Hub
	Workspaces   Workspaces
	Processes    Processes
	Repositories desk.Finder
	Log          *slog.Logger
}

func (a API) log() *slog.Logger {
	if a.Log != nil {
		return a.Log
	}
	return slog.Default()
}

func refuse(w http.ResponseWriter, status int, message string) {
	calls.Write(w, status, apigen.APIError{Message: message})
}

// StreamEvents answers GET /workspaces/api/events.
func (a API) StreamEvents(w http.ResponseWriter, r *http.Request) {
	a.hints(w, r, "g")
}

// StreamWorkspaceEvents answers GET /workspaces/api/workspaces/{id}/events: one
// ACTIVE workspace's hints; any other id is 404, as Java's resolveActive
// answers.
func (a API) StreamWorkspaceEvents(w http.ResponseWriter, r *http.Request) {
	raw := r.PathValue("id")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		refuse(w, http.StatusNotFound, "Workspace not found: "+calls.Cut(raw, 64))
		return
	}
	row, err := a.Workspaces.FindActiveWorkspace(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			refuse(w, http.StatusNotFound, "Workspace not found: "+raw)
			return
		}
		level := slog.LevelError
		if httpx.CallerGone(r, err) {
			level = slog.LevelDebug // the caller left; nothing is wrong here (qits-4800)
		}
		a.log().Log(r.Context(), level, "could not read a workspace for its event stream", "workspace", id, "error", err)
		refuse(w, http.StatusInternalServerError, "The request could not be completed.")
		return
	}
	if !desk.MayUse(r.Context(), a.Repositories, row.Repository().Key()) {
		refuse(w, http.StatusForbidden, desk.OwnProject)
		return
	}
	key, _ := channelKey("", id)
	a.hints(w, r, key)
}

// hints streams a channel's hints, and a ping every heartbeat, until the
// browser goes or falls too far behind.
func (a API) hints(w http.ResponseWriter, r *http.Request, key string) {
	if !a.Hub.admit() {
		refuse(w, http.StatusServiceUnavailable, "Too many event streams are open; try again later.")
		return
	}
	defer a.Hub.release()
	sub := a.Hub.subscribe(key)
	defer a.Hub.unsubscribe(key, sub)
	out := a.open(w)
	beat := time.NewTicker(a.Hub.Heartbeat)
	defer beat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-sub.dropped:
			return
		case hint := <-sub.hints:
			if out.send(hint) != nil {
				return
			}
		case <-beat.C:
			if out.send(ping) != nil {
				return
			}
		}
	}
}

// frame is a process frame on the wire (Java TechnicalProcessFrame): every
// field, null where it has no value.
type frame struct {
	Segment    *string `json:"segment"`
	Kind       string  `json:"kind"`
	Seq        int64   `json:"seq"`
	Line       *string `json:"line"`
	Status     *string `json:"status"`
	Hint       *string `json:"hint"`
	HintTarget *string `json:"hintTarget"`
}

func wire(f lifecycle.Frame) frame {
	return frame{Segment: nullable(f.Segment), Kind: f.Kind, Seq: f.Seq, Line: nullable(f.Line), Status: nullable(f.Status)}
}

// StreamTechnicalProcess answers
// GET /workspaces/api/technical-processes/{id}/events: every frame it holds, then the
// new ones as they come, then done, and the stream ends. An unknown or
// evicted id is 404, which EventSource does not retry.
func (a API) StreamTechnicalProcess(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, ok := a.Processes.Find(id)
	if !ok {
		refuse(w, http.StatusNotFound, "Unknown technical process")
		return
	}
	if desk.Bound(r.Context()) {
		row, err := a.Workspaces.GetWorkspace(r.Context(), p.RowID)
		if err != nil || !desk.MayUse(r.Context(), a.Repositories, row.Repository().Key()) {
			refuse(w, http.StatusForbidden, desk.OwnProject)
			return
		}
	}
	if !a.Hub.admit() {
		refuse(w, http.StatusServiceUnavailable, "Too many event streams are open; try again later.")
		return
	}
	defer a.Hub.release()
	out := a.open(w)
	beat := time.NewTicker(a.Hub.Heartbeat)
	defer beat.Stop()
	last := int64(-1)
	for {
		changed := p.Changed()
		frames, done := p.FramesAfter(last)
		for _, f := range frames {
			if out.sendJSON(wire(f)) != nil {
				return
			}
			last = f.Seq
		}
		if done {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		case <-beat.C:
			if out.sendJSON(frame{Kind: "ping", Seq: -1}) != nil {
				return
			}
		}
	}
}

// --- writing ------------------------------------------------------------------------------

type sse struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	timeout time.Duration
}

// open answers 200 with the stream's headers at once, so the browser knows
// the stream is open before the first hint.
func (a API) open(w http.ResponseWriter) *sse {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	out := &sse{w: w, rc: http.NewResponseController(w), timeout: a.Hub.WriteTimeout}
	_ = out.rc.Flush()
	return out
}

// send writes one event. Each write has its own deadline: a browser that
// stops reading fails the write, and the stream ends.
func (o *sse) send(data string) error {
	_ = o.rc.SetWriteDeadline(time.Now().Add(o.timeout))
	if _, err := o.w.Write([]byte("data:" + data + "\n\n")); err != nil {
		return err
	}
	return o.rc.Flush()
}

func (o *sse) sendJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return o.send(string(raw))
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// --- the daemons' nudges ------------------------------------------------------------------

// DaemonListener turns a daemon's WorkspaceChanged nudge into its hint on
// the workspace's channel (Java WorkspaceDaemonRegistry.onWorkspaceChanged).
// An unknown topic is ignored. Register it with daemonhost.Registry.Listen.
type DaemonListener struct{ Hub *Hub }

func (DaemonListener) DaemonConnected(daemonhost.Info) {}
func (DaemonListener) DaemonDisconnected(int64)        {}

func (l DaemonListener) DaemonFrame(workspaceID int64, m daemonproto.Message) {
	changed, ok := m.(daemonproto.WorkspaceChanged)
	if !ok {
		return
	}
	t, ok := TopicOf(daemonproto.V(changed.Topic))
	if !ok {
		return
	}
	l.Hub.Fire("", workspaceID, t)
}

var _ daemonhost.Listener = DaemonListener{}
