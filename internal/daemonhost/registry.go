// Package daemonhost is the service's end of the workspace daemon's wire (the Java service's
// daemonhost package): the control socket each daemon dials (/workspaces/daemon/{id}), the
// registry of the connected daemons, the reverse tunnel that carries every HTTP and WebSocket
// call into a daemon (/workspaces/daemon/stream/<nonce>), and a client for the daemon's own API.
//
// Other packages use it through Host: Registry says which daemons are connected and sends them
// frames, Listener hears a daemon connect, send frames and go, and Client calls a daemon's API.
package daemonhost

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
)

// ErrNotConnected means no daemon is connected for the workspace.
var ErrNotConnected = errors.New("daemonhost: no workspace daemon connected")

// ErrGone means the daemon went away before it answered.
var ErrGone = errors.New("daemonhost: the workspace daemon disconnected")

// Info is what a connected daemon said about itself in its Hello.
type Info struct {
	// WorkspaceID is the workspace row id the daemon dialled with.
	WorkspaceID int64
	// ConnectedAt is when this connection opened. A reconnect has a new one.
	ConnectedAt time.Time
	// Label is the workspace label the daemon announced (Hello.workspaceId).
	Label  string
	RepoID string
	// DaemonVersion and DaemonBuildTime are the daemon binary's release; empty and nil for an
	// older daemon.
	DaemonVersion     string
	DaemonBuildTime   *time.Time
	CapabilityVersion int
}

// Listener hears the control sockets. Its methods run on the connection's read goroutine, in
// frame order: they must return quickly and do slow work elsewhere.
type Listener interface {
	// DaemonConnected runs after a daemon's Hello was acknowledged.
	DaemonConnected(info Info)
	// DaemonFrame runs for every frame the daemon sends, after the registry has handled its
	// own (Hello, command output and exits, describe and config answers).
	DaemonFrame(workspaceID int64, m daemonproto.Message)
	// DaemonDisconnected runs when the workspace's current connection closed.
	DaemonDisconnected(workspaceID int64)
}

// CommandResult is a RunCommand's outcome.
type CommandResult struct {
	ExitCode       int
	Stdout, Stderr string
}

// Registry is the connected daemons, one per workspace row (WorkspaceDaemonRegistry).
type Registry struct {
	log *slog.Logger

	mu        sync.Mutex
	conns     map[int64]*conn
	listeners []Listener

	// gone is told a workspace's current connection closed (the tunnel's pending nonces).
	gone func(workspaceID int64)
}

// NewRegistry returns an empty registry.
func NewRegistry(log *slog.Logger) *Registry {
	if log == nil {
		log = slog.Default()
	}
	return &Registry{log: log, conns: map[int64]*conn{}}
}

// Listen adds a listener. Add listeners before the server starts.
func (r *Registry) Listen(l Listener) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listeners = append(r.listeners, l)
}

// conn is one daemon's control socket.
type conn struct {
	ws          *websocket.Conn
	workspaceID int64
	connectedAt time.Time

	mu        sync.Mutex
	info      Info
	commands  map[string]*pendingCommand
	describes []chan daemonproto.WorkspaceInfo
	configs   map[string]chan daemonproto.ConfigView
	closed    bool
}

type pendingCommand struct {
	stdout, stderr strings.Builder
	done           chan CommandResult
}

func (r *Registry) register(id int64, ws *websocket.Conn) *conn {
	c := &conn{
		ws: ws, workspaceID: id, connectedAt: time.Now(),
		commands: map[string]*pendingCommand{},
		configs:  map[string]chan daemonproto.ConfigView{},
	}
	c.info = Info{WorkspaceID: id, ConnectedAt: c.connectedAt}
	r.mu.Lock()
	r.conns[id] = c
	r.mu.Unlock()
	r.log.Debug("workspace daemon connected", "workspace", id)
	return c
}

// unregister forgets c if it is still the workspace's connection, and fails what waits on it.
func (r *Registry) unregister(c *conn) {
	r.mu.Lock()
	current := r.conns[c.workspaceID] == c
	if current {
		delete(r.conns, c.workspaceID)
	}
	listeners := append([]Listener(nil), r.listeners...)
	r.mu.Unlock()
	c.fail()
	r.log.Debug("workspace daemon disconnected", "workspace", c.workspaceID, "current", current)
	if !current {
		// A newer connection replaced this one: its tunnel and its listeners are not ours to end.
		return
	}
	if r.gone != nil {
		r.gone(c.workspaceID)
	}
	for _, l := range listeners {
		l.DaemonDisconnected(c.workspaceID)
	}
}

func (r *Registry) current(id int64) *conn {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.conns[id]
}

// Live reports whether a daemon is connected for the workspace.
func (r *Registry) Live(workspaceID int64) bool { return r.current(workspaceID) != nil }

// Drop closes the workspace's control socket, when one is open. Its daemon may dial again if its
// token still admits it.
func (r *Registry) Drop(workspaceID int64) {
	if c := r.current(workspaceID); c != nil {
		_ = c.ws.CloseNow()
	}
}

// Lookup returns the connected daemon's Info.
func (r *Registry) Lookup(workspaceID int64) (Info, bool) {
	c := r.current(workspaceID)
	if c == nil {
		return Info{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.info, true
}

// All returns the Info of every connected daemon.
func (r *Registry) All() []Info {
	r.mu.Lock()
	conns := make([]*conn, 0, len(r.conns))
	for _, c := range r.conns {
		conns = append(conns, c)
	}
	r.mu.Unlock()
	out := make([]Info, 0, len(conns))
	for _, c := range conns {
		c.mu.Lock()
		out = append(out, c.info)
		c.mu.Unlock()
	}
	return out
}

// Send sends m to the workspace's daemon.
func (r *Registry) Send(ctx context.Context, workspaceID int64, m daemonproto.Message) error {
	c := r.current(workspaceID)
	if c == nil {
		return ErrNotConnected
	}
	return c.send(ctx, m)
}

func (c *conn) send(ctx context.Context, m daemonproto.Message) error {
	frame, err := daemonproto.Encode(m)
	if err != nil {
		return err
	}
	return c.ws.Write(ctx, websocket.MessageText, frame)
}

// RunCommand runs argv in the workspace's container and waits for its exit.
func (r *Registry) RunCommand(ctx context.Context, workspaceID int64, argv []string, cwd *string,
	env []daemonproto.EnvVar) (CommandResult, error) {
	c := r.current(workspaceID)
	if c == nil {
		return CommandResult{}, ErrNotConnected
	}
	id := newID()
	p := &pendingCommand{done: make(chan CommandResult, 1)}
	if !c.expect(func() { c.commands[id] = p }) {
		return CommandResult{}, ErrGone
	}
	defer c.forget(func() { delete(c.commands, id) })
	if err := c.send(ctx, daemonproto.RunCommand{CorrelationID: &id, Argv: argv, Cwd: cwd, Env: env}); err != nil {
		return CommandResult{}, err
	}
	select {
	case res, ok := <-p.done:
		if !ok {
			return CommandResult{}, ErrGone
		}
		return res, nil
	case <-ctx.Done():
		return CommandResult{}, ctx.Err()
	}
}

// Describe asks the daemon for its WorkspaceInfo. Answers are matched first in, first out, as
// the daemon's WorkspaceInfo carries no correlation id.
func (r *Registry) Describe(ctx context.Context, workspaceID int64) (daemonproto.WorkspaceInfo, error) {
	c := r.current(workspaceID)
	if c == nil {
		return daemonproto.WorkspaceInfo{}, ErrNotConnected
	}
	ch := make(chan daemonproto.WorkspaceInfo, 1)
	if !c.expect(func() { c.describes = append(c.describes, ch) }) {
		return daemonproto.WorkspaceInfo{}, ErrGone
	}
	id := newID()
	if err := c.send(ctx, daemonproto.Describe{CorrelationID: &id}); err != nil {
		return daemonproto.WorkspaceInfo{}, err
	}
	select {
	case info, ok := <-ch:
		if !ok {
			return daemonproto.WorkspaceInfo{}, ErrGone
		}
		return info, nil
	case <-ctx.Done():
		return daemonproto.WorkspaceInfo{}, ctx.Err()
	}
}

// DescribeConfig asks the daemon for the checkout's parsed .qits-config.yml.
func (r *Registry) DescribeConfig(ctx context.Context, workspaceID int64) (daemonproto.ConfigView, error) {
	c := r.current(workspaceID)
	if c == nil {
		return daemonproto.ConfigView{}, ErrNotConnected
	}
	id := newID()
	ch := make(chan daemonproto.ConfigView, 1)
	if !c.expect(func() { c.configs[id] = ch }) {
		return daemonproto.ConfigView{}, ErrGone
	}
	defer c.forget(func() { delete(c.configs, id) })
	if err := c.send(ctx, daemonproto.DescribeConfig{CorrelationID: &id}); err != nil {
		return daemonproto.ConfigView{}, err
	}
	select {
	case view, ok := <-ch:
		if !ok {
			return daemonproto.ConfigView{}, ErrGone
		}
		return view, nil
	case <-ctx.Done():
		return daemonproto.ConfigView{}, ctx.Err()
	}
}

// PullFromOrigin hints the daemon that branch moved on the git host. Without a daemon it does
// nothing, as in Java.
func (r *Registry) PullFromOrigin(ctx context.Context, workspaceID int64, branch string) error {
	c := r.current(workspaceID)
	if c == nil {
		r.log.Debug("pull from origin: no workspace daemon connected", "workspace", workspaceID, "branch", branch)
		return nil
	}
	id := newID()
	return c.send(ctx, daemonproto.PullBranch{CorrelationID: &id, Branch: &branch})
}

func (c *conn) expect(add func()) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	add()
	return true
}

func (c *conn) forget(remove func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	remove()
}

// fail ends everything waiting on c.
func (c *conn) fail() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	for id, p := range c.commands {
		close(p.done)
		delete(c.commands, id)
	}
	for _, ch := range c.describes {
		close(ch)
	}
	c.describes = nil
	for id, ch := range c.configs {
		close(ch)
		delete(c.configs, id)
	}
}

// onFrame handles one decoded frame (WorkspaceDaemonRegistry.onMessage).
func (r *Registry) onFrame(ctx context.Context, c *conn, m daemonproto.Message) {
	switch m := m.(type) {
	case daemonproto.Hello:
		r.log.Info("workspace daemon hello", "workspace", c.workspaceID, "label", daemonproto.V(m.WorkspaceID),
			"repo", daemonproto.V(m.RepoID), "capability", m.CapabilityVersion,
			"daemonVersion", daemonproto.V(m.DaemonVersion), "built", daemonproto.V(m.DaemonBuildTime))
		c.mu.Lock()
		c.info.Label = daemonproto.V(m.WorkspaceID)
		c.info.RepoID = daemonproto.V(m.RepoID)
		c.info.DaemonVersion = daemonproto.V(m.DaemonVersion)
		c.info.DaemonBuildTime = parseInstant(m.DaemonBuildTime)
		c.info.CapabilityVersion = m.CapabilityVersion
		info := c.info
		c.mu.Unlock()
		if err := c.send(ctx, daemonproto.Ack{}); err != nil {
			r.log.Debug("could not acknowledge a workspace daemon", "workspace", c.workspaceID, "error", err)
		}
		for _, l := range r.listenersNow() {
			l.DaemonConnected(info)
		}
	case daemonproto.DaemonLog:
		r.log.Info("workspace daemon log", "workspace", c.workspaceID,
			"level", daemonproto.V(m.Level), "message", daemonproto.V(m.Message))
	case daemonproto.CommandChunk:
		if daemonproto.V(m.CorrelationID) != daemonproto.ProvisionCorrelationID {
			c.mu.Lock()
			if p := c.commands[daemonproto.V(m.CorrelationID)]; p != nil {
				if m.Stream == daemonproto.StreamStderr {
					p.stderr.WriteString(daemonproto.V(m.Text))
				} else {
					p.stdout.WriteString(daemonproto.V(m.Text))
				}
			}
			c.mu.Unlock()
		}
	case daemonproto.CommandExit:
		c.mu.Lock()
		id := daemonproto.V(m.CorrelationID)
		if p := c.commands[id]; p != nil {
			delete(c.commands, id)
			p.done <- CommandResult{ExitCode: m.ExitCode, Stdout: p.stdout.String(), Stderr: p.stderr.String()}
		}
		c.mu.Unlock()
	case daemonproto.WorkspaceInfo:
		c.mu.Lock()
		if len(c.describes) > 0 {
			ch := c.describes[0]
			c.describes = c.describes[1:]
			ch <- m
		}
		c.mu.Unlock()
	case daemonproto.ConfigView:
		c.mu.Lock()
		id := daemonproto.V(m.CorrelationID)
		if ch := c.configs[id]; ch != nil {
			delete(c.configs, id)
			ch <- m
		}
		c.mu.Unlock()
	}
	for _, l := range r.listenersNow() {
		l.DaemonFrame(c.workspaceID, m)
	}
}

func (r *Registry) listenersNow() []Listener {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Listener(nil), r.listeners...)
}

// parseInstant reads the daemon's ISO-8601 build time; nil when absent or unreadable.
func parseInstant(s *string) *time.Time {
	if s == nil || strings.TrimSpace(*s) == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, *s)
	if err != nil {
		return nil
	}
	return &t
}

// newID is a correlation id: a UUID, as Java's Ids.newId.
func newID() string {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.NewString()
	}
	return id.String()
}
