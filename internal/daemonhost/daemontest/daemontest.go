// Package daemontest is a fake workspace daemon for tests: it dials the control socket as
// qits-workspace-daemon does, says Hello, answers the requests the service sends, and serves
// OpenStream by dialling back and handing the stream to an http.Handler, its "API".
package daemontest

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
)

// Daemon is a fake daemon. Set its fields, then Connect.
type Daemon struct {
	// Base is the service's URL, http://host:port.
	Base string
	// WorkspaceID is the row id the daemon dials with (the path segment).
	WorkspaceID string
	// Bearer is sent on the control socket and on every dial-back, when set.
	Bearer string
	// DialBackBearer replaces Bearer on dial-backs when set.
	DialBackBearer string
	// Capability is the Hello's capability version; daemonproto.CapabilityVersion when zero.
	Capability int
	// NoDialBack makes the daemon ignore OpenStream, as a daemon that never dials back.
	NoDialBack bool
	// API serves the streams the service opens.
	API http.Handler
	// Header is sent on the control socket and on every dial-back, as the edge forwards what the
	// real daemon sends (Origin, X-Forwarded-*).
	Header http.Header

	ws       *websocket.Conn
	frames   chan daemonproto.Message
	listener *streamListener
	server   *http.Server
	mu       sync.Mutex
	streams  int
}

// Connect dials the control socket and sends Hello. It returns the HTTP status of a refused
// upgrade, or 101.
func (d *Daemon) Connect(t testing.TB) int {
	t.Helper()
	url := "ws" + strings.TrimPrefix(d.Base, "http") + "/workspaces/daemon/" + d.WorkspaceID
	opts := &websocket.DialOptions{HTTPHeader: d.Header.Clone()}
	if opts.HTTPHeader == nil {
		opts.HTTPHeader = http.Header{}
	}
	if d.Bearer != "" {
		opts.HTTPHeader.Set("Authorization", "Bearer "+d.Bearer)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, res, err := websocket.Dial(ctx, url, opts)
	if err != nil {
		if res != nil {
			return res.StatusCode
		}
		t.Fatalf("dial the control socket: %v", err)
	}
	ws.SetReadLimit(16 << 20)
	d.ws = ws
	d.frames = make(chan daemonproto.Message, 64)
	d.listener = &streamListener{conns: make(chan net.Conn), done: make(chan struct{})}
	api := d.API
	if api == nil {
		api = http.NotFoundHandler()
	}
	d.server = &http.Server{Handler: api}
	go func() { _ = d.server.Serve(d.listener) }()
	t.Cleanup(d.Close)
	go d.read()
	capability := d.Capability
	if capability == 0 {
		capability = daemonproto.CapabilityVersion
	}
	d.Send(t, daemonproto.Hello{WorkspaceID: daemonproto.S("ws-" + d.WorkspaceID),
		RepoID: daemonproto.S("repo-1"), CapabilityVersion: capability,
		DaemonVersion: daemonproto.S("2026.1207.54643"), DaemonBuildTime: daemonproto.S("2026-12-07T05:46:43Z")})
	return http.StatusSwitchingProtocols
}

// Send sends a frame to the service.
func (d *Daemon) Send(t testing.TB, m daemonproto.Message) {
	t.Helper()
	frame, err := daemonproto.Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.ws.Write(context.Background(), websocket.MessageText, frame); err != nil {
		t.Fatalf("send %s: %v", m.Type(), err)
	}
}

// SendRaw sends a text frame as is.
func (d *Daemon) SendRaw(t testing.TB, frame string) {
	t.Helper()
	if err := d.ws.Write(context.Background(), websocket.MessageText, []byte(frame)); err != nil {
		t.Fatal(err)
	}
}

// Next returns the next frame the service sent, or fails. An OpenStream is in it only with
// NoDialBack.
func (d *Daemon) Next(t testing.TB) daemonproto.Message {
	t.Helper()
	select {
	case m := <-d.frames:
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("no frame from the service")
		return nil
	}
}

// NextWithin returns the next frame the service sent within wait, or nil.
func (d *Daemon) NextWithin(wait time.Duration) daemonproto.Message {
	select {
	case m := <-d.frames:
		return m
	case <-time.After(wait):
		return nil
	}
}

// Streams is the number of streams the daemon dialled back for.
func (d *Daemon) Streams() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.streams
}

// Close hangs up the control socket. Streams already open stay open.
func (d *Daemon) Close() {
	if d.ws != nil {
		_ = d.ws.Close(websocket.StatusNormalClosure, "")
	}
}

// Shutdown hangs up the control socket and every stream.
func (d *Daemon) Shutdown() {
	d.Close()
	if d.server != nil {
		_ = d.server.Close()
	}
}

func (d *Daemon) read() {
	for {
		_, data, err := d.ws.Read(context.Background())
		if err != nil {
			return
		}
		m, err := daemonproto.Decode(data)
		if err != nil {
			continue
		}
		switch m := m.(type) {
		case daemonproto.OpenStream:
			if !d.NoDialBack {
				go d.dialBack(daemonproto.V(m.Path))
				continue
			}
		case daemonproto.RunCommand:
			d.answer(daemonproto.CommandChunk{CorrelationID: m.CorrelationID, Stream: daemonproto.StreamStdout, Text: daemonproto.S("hi\n")})
			d.answer(daemonproto.CommandChunk{CorrelationID: m.CorrelationID, Stream: daemonproto.StreamStderr, Text: daemonproto.S("warn\n")})
			d.answer(daemonproto.CommandExit{CorrelationID: m.CorrelationID, ExitCode: 3})
		case daemonproto.Describe:
			d.answer(daemonproto.WorkspaceInfo{WorkspaceID: daemonproto.S("ws-" + d.WorkspaceID),
				RepoID: daemonproto.S("repo-1"), Head: daemonproto.S("deadbeef"), Dirty: true})
		case daemonproto.DescribeConfig:
			d.answer(daemonproto.ConfigView{WorkspaceID: daemonproto.S("ws-" + d.WorkspaceID),
				CorrelationID: m.CorrelationID, ConfigJSON: daemonproto.S("{}")})
		}
		d.frames <- m
	}
}

func (d *Daemon) answer(m daemonproto.Message) {
	frame, _ := daemonproto.Encode(m)
	_ = d.ws.Write(context.Background(), websocket.MessageText, frame)
}

// dialBack dials the service for a stream and serves the API on it, as DaemonStreamTunnel does.
func (d *Daemon) dialBack(path string) {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return // the daemon refuses a path that is not host-relative
	}
	opts := &websocket.DialOptions{HTTPHeader: d.Header.Clone()}
	if opts.HTTPHeader == nil {
		opts.HTTPHeader = http.Header{}
	}
	bearer := d.Bearer
	if d.DialBackBearer != "" {
		bearer = d.DialBackBearer
	}
	if bearer != "" {
		opts.HTTPHeader.Set("Authorization", "Bearer "+bearer)
	}
	ws, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(d.Base, "http")+path, opts)
	if err != nil {
		return
	}
	d.mu.Lock()
	d.streams++
	d.mu.Unlock()
	stream := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	// http.Server stops its background read on a hijack with a past read deadline, which on a
	// WebSocket's NetConn closes the socket. A pipe in between keeps deadlines harmless.
	conn, inner := net.Pipe()
	go func() { _, _ = io.Copy(inner, stream); _ = inner.Close() }()
	go func() { _, _ = io.Copy(stream, inner); _ = stream.Close() }()
	select {
	case d.listener.conns <- conn:
	case <-d.listener.done:
		_ = conn.Close()
	}
}

// streamListener hands the dial-backs to the API server.
type streamListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *streamListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, errors.New("closed")
	}
}

func (l *streamListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *streamListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }
