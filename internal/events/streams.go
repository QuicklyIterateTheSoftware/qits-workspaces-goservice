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
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apijson"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const prefix = "/workspaces/api"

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

// Handlers are the three stream routes, by their ServeMux pattern. The role
// checks are the route table's (internal/api).
//
// A bound desk streams only a workspace, or a process of a workspace, of a
// repository in its project (repos answers that); the global stream carries
// topic names only.
func Handlers(h *Hub, workspaces Workspaces, processes Processes, repos desk.Finder, log *slog.Logger) map[string]http.Handler {
	if log == nil {
		log = slog.Default()
	}
	s := &streams{hub: h, workspaces: workspaces, processes: processes, repos: repos, log: log}
	return map[string]http.Handler{
		"GET " + prefix + "/events":                          http.HandlerFunc(s.global),
		"GET " + prefix + "/workspaces/{id}/events":          http.HandlerFunc(s.workspace),
		"GET " + prefix + "/technical-processes/{id}/events": http.HandlerFunc(s.process),
	}
}

type streams struct {
	hub        *Hub
	workspaces Workspaces
	processes  Processes
	repos      desk.Finder
	log        *slog.Logger
}

func (s *streams) global(w http.ResponseWriter, r *http.Request) {
	s.hints(w, r, "g")
}

// workspace streams one ACTIVE workspace's hints; any other id is 404, as
// Java's resolveActive answers.
func (s *streams) workspace(w http.ResponseWriter, r *http.Request) {
	raw := r.PathValue("id")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		apijson.Write(w, http.StatusNotFound, apijson.Problem{Message: "Workspace not found: " + cut(raw, 64)})
		return
	}
	row, err := s.workspaces.FindActiveWorkspace(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			apijson.Write(w, http.StatusNotFound, apijson.Problem{Message: "Workspace not found: " + raw})
			return
		}
		level := slog.LevelError
		if httpx.CallerGone(r, err) {
			level = slog.LevelDebug // the caller left; nothing is wrong here (qits-4800)
		}
		s.log.Log(r.Context(), level, "could not read a workspace for its event stream", "workspace", id, "error", err)
		apijson.Write(w, http.StatusInternalServerError, apijson.Problem{Message: "The request could not be completed."})
		return
	}
	if !desk.MayUse(r, s.repos, row.RepositoryID) {
		apijson.Write(w, http.StatusForbidden, apijson.Problem{Message: desk.OwnProject})
		return
	}
	key, _ := channelKey("", id)
	s.hints(w, r, key)
}

// hints streams a channel's hints, and a ping every heartbeat, until the
// browser goes or falls too far behind.
func (s *streams) hints(w http.ResponseWriter, r *http.Request, key string) {
	if !s.hub.admit() {
		apijson.Write(w, http.StatusServiceUnavailable, apijson.Problem{Message: "Too many event streams are open; try again later."})
		return
	}
	defer s.hub.release()
	sub := s.hub.subscribe(key)
	defer s.hub.unsubscribe(key, sub)
	out := s.open(w)
	beat := time.NewTicker(s.hub.Heartbeat)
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

// process streams one technical process: every frame it holds, then the
// new ones as they come, then done, and the stream ends. An unknown or
// evicted id is 404, which EventSource does not retry.
func (s *streams) process(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, ok := s.processes.Find(id)
	if !ok {
		apijson.Write(w, http.StatusNotFound, apijson.Problem{Message: "Unknown technical process"})
		return
	}
	if desk.Bound(r) {
		row, err := s.workspaces.GetWorkspace(r.Context(), p.RowID)
		if err != nil || !desk.MayUse(r, s.repos, row.RepositoryID) {
			apijson.Write(w, http.StatusForbidden, apijson.Problem{Message: desk.OwnProject})
			return
		}
	}
	if !s.hub.admit() {
		apijson.Write(w, http.StatusServiceUnavailable, apijson.Problem{Message: "Too many event streams are open; try again later."})
		return
	}
	defer s.hub.release()
	out := s.open(w)
	beat := time.NewTicker(s.hub.Heartbeat)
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
func (s *streams) open(w http.ResponseWriter) *sse {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	out := &sse{w: w, rc: http.NewResponseController(w), timeout: s.hub.WriteTimeout}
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

func cut(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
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
