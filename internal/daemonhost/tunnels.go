package daemonhost

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/refusal"
)

// StreamPathPrefix is where a daemon dials back for a stream: a contract with the daemon's
// DaemonStreamTunnel.
const StreamPathPrefix = "/workspaces/daemon/stream/"

// DefaultNonceTTL is how long a minted nonce may be claimed (qits.workspace.daemon-tunnel.
// nonce-ttl-ms).
const DefaultNonceTTL = 10 * time.Second

// maxTunnelWrite bounds one WebSocket message on a stream. The daemon's Vert.x client refuses a
// frame over 64 KiB, and a byte stream has no message boundaries to keep.
const maxTunnelWrite = 32 * 1024

// ErrNoTunnel means the workspace's daemon cannot be reached: none is connected, or it is too
// old to serve a stream.
var ErrNoTunnel = errors.New("daemonhost: the workspace daemon has no tunnel")

// DialBack is what a dial-back must present beside its nonce. A workspace holding a token dials
// back through the edge with it, so its bearer's subject must be the token's; a workspace
// holding none dials back on the nonce alone.
type DialBack struct {
	TokenBound   bool
	BoundSubject string
	// Bearer is what every call through the tunnel presents to the daemon.
	Bearer string
}

// DialBacks reads a workspace's DialBack off its row, when a tunnel opens. An error opens none.
type DialBacks func(ctx context.Context, workspaceID int64) (DialBack, error)

// Tunnels is the service's end of the reverse tunnel (WorkspaceTunnels).
//
// Java parks each proxy connection on a loopback listener until the daemon dials back. Go's
// http.Transport takes a dial function, so here a dial is the whole exchange: mint a nonce, send
// OpenStream, and return the dial-back's WebSocket as the connection.
type Tunnels struct {
	registry  *Registry
	dialBacks DialBacks
	log       *slog.Logger
	// NonceTTL is how long a nonce may be claimed; DefaultNonceTTL when zero.
	NonceTTL time.Duration

	mu         sync.Mutex
	pending    map[string]*parked
	transports map[int64]*tunnel
}

// parked is a dial waiting for its daemon.
type parked struct {
	workspaceID int64
	dialBack    DialBack
	conn        chan net.Conn // receives the dial-back; closed when the daemon went
}

// tunnel is one workspace connection's transport. A reconnect gets a new one, so a pooled
// connection never outlives the daemon connection it was opened through.
type tunnel struct {
	connectedAt time.Time
	transport   *http.Transport
	bearer      string
}

// RoundTrip sends r with the daemon's bearer, whatever the caller put there: it is the only place
// that knows which secret this workspace's daemon has.
func (t *tunnel) RoundTrip(r *http.Request) (*http.Response, error) {
	out := r.Clone(r.Context())
	out.Header.Set("Authorization", "Bearer "+t.bearer)
	return t.transport.RoundTrip(out)
}

// NewTunnels returns the tunnels of the registry's daemons.
func NewTunnels(registry *Registry, dialBacks DialBacks, log *slog.Logger) *Tunnels {
	if log == nil {
		log = slog.Default()
	}
	t := &Tunnels{
		registry: registry, dialBacks: dialBacks, log: log,
		pending: map[string]*parked{}, transports: map[int64]*tunnel{},
	}
	registry.gone = t.daemonGone
	return t
}

// capable reports whether the workspace's daemon is connected and serves streams.
func (t *Tunnels) capable(workspaceID int64) (Info, bool) {
	info, ok := t.registry.Lookup(workspaceID)
	return info, ok && info.CapabilityVersion >= daemonproto.TunnelCapabilityVersion
}

// Transport returns the round tripper that reaches the workspace's daemon through its tunnel and
// presents its bearer, or ErrNoTunnel. Use it for this workspace only: it is closed with the daemon connection.
func (t *Tunnels) Transport(ctx context.Context, workspaceID int64) (http.RoundTripper, error) {
	info, ok := t.capable(workspaceID)
	t.mu.Lock()
	existing := t.transports[workspaceID]
	if !ok {
		delete(t.transports, workspaceID)
		t.mu.Unlock()
		if existing != nil {
			existing.transport.CloseIdleConnections()
		}
		return nil, ErrNoTunnel
	}
	if existing != nil && existing.connectedAt.Equal(info.ConnectedAt) {
		t.mu.Unlock()
		return existing, nil
	}
	t.mu.Unlock()
	if existing != nil {
		existing.transport.CloseIdleConnections()
	}
	dialBack := DialBack{}
	if t.dialBacks != nil {
		var err error
		if dialBack, err = t.dialBacks(ctx, workspaceID); err != nil {
			return nil, err
		}
	}
	fresh := &tunnel{connectedAt: info.ConnectedAt, bearer: dialBack.Bearer}
	fresh.transport = &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return t.dial(ctx, workspaceID, dialBack)
		},
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     90 * time.Second,
	}
	t.mu.Lock()
	if cur := t.transports[workspaceID]; cur != nil && cur.connectedAt.Equal(info.ConnectedAt) {
		t.mu.Unlock()
		return cur, nil // another request opened it first
	}
	t.transports[workspaceID] = fresh
	t.mu.Unlock()
	return fresh, nil
}

// dial asks the daemon for a stream and waits for it to dial back.
func (t *Tunnels) dial(ctx context.Context, workspaceID int64, dialBack DialBack) (net.Conn, error) {
	// Asked again per connection: a daemon may have reconnected on an older image.
	if _, ok := t.capable(workspaceID); !ok {
		return nil, ErrNoTunnel
	}
	nonce, err := mintNonce()
	if err != nil {
		return nil, err
	}
	p := &parked{workspaceID: workspaceID, dialBack: dialBack, conn: make(chan net.Conn, 1)}
	// Registered before the frame goes out: the dial-back may arrive before Send returns.
	t.mu.Lock()
	t.pending[nonce] = p
	t.mu.Unlock()
	path := StreamPathPrefix + nonce
	if err := t.registry.Send(ctx, workspaceID, daemonproto.OpenStream{Nonce: &nonce, Path: &path}); err != nil {
		t.unpark(nonce)
		return nil, err
	}
	ttl := t.NonceTTL
	if ttl <= 0 {
		ttl = DefaultNonceTTL
	}
	timer := time.NewTimer(ttl)
	defer timer.Stop()
	select {
	case c, ok := <-p.conn:
		if !ok {
			return nil, ErrGone
		}
		return c, nil
	case <-timer.C:
		if t.unpark(nonce) {
			t.log.Debug("daemon tunnel stream expired unclaimed", "workspace", workspaceID)
			return nil, errors.New("daemonhost: the workspace daemon did not dial back")
		}
	case <-ctx.Done():
		if t.unpark(nonce) {
			return nil, ctx.Err()
		}
	}
	// Claimed in the same instant the wait ended: take the stream rather than strand it.
	if c, ok := <-p.conn; ok {
		return c, nil
	}
	return nil, ErrGone
}

// unpark removes a nonce; false when it was claimed already.
func (t *Tunnels) unpark(nonce string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.pending[nonce]; !ok {
		return false
	}
	delete(t.pending, nonce)
	return true
}

// claim takes a nonce, once.
func (t *Tunnels) claim(nonce string) *parked {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.pending[nonce]
	delete(t.pending, nonce)
	return p
}

// daemonGone drops the workspace's pending nonces. Live streams survive: each is its own
// connection, so a control socket that reconnects leaves an open terminal open.
func (t *Tunnels) daemonGone(workspaceID int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for nonce, p := range t.pending {
		if p.workspaceID == workspaceID {
			delete(t.pending, nonce)
			close(p.conn)
		}
	}
}

// Pending is the number of nonces waiting for their daemon.
func (t *Tunnels) Pending() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.pending)
}

// StreamHandler serves the dial-back: /workspaces/daemon/stream/<nonce> (DaemonStreamRoute). The
// nonce is the authentication; an unknown or used one is a bare 404. A workspace holding a token
// also needs the bearer of that token: the route sits behind no role check, so a bearer, when
// one is sent, is checked by validate.
func (t *Tunnels) StreamHandler(validate func(http.Handler) http.Handler) http.Handler {
	serve := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nonce, ok := strings.CutPrefix(r.URL.Path, StreamPathPrefix)
		if !ok || nonce == "" {
			refusal.Refuse(r, t.log, "the daemon tunnel: no nonce")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		p := t.claim(nonce)
		if p == nil {
			refusal.RefuseInfo(r, t.log, "the daemon tunnel: an unknown or used nonce")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if claims := auth.ClaimsFrom(r.Context()); !admits(p.dialBack, claims) {
			subject := ""
			if claims != nil {
				subject = claims.Subject
			}
			refusal.Refuse(r, t.log, "the daemon tunnel: not the bearer of the workspace's token",
				"workspace", p.workspaceID, "subject", subject, "bound", p.dialBack.BoundSubject)
			close(p.conn)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		ws, err := websocket.Accept(w, r, acceptOptions)
		if err != nil {
			refusal.Refuse(r, t.log, "the daemon tunnel: the WebSocket upgrade failed", "workspace", p.workspaceID, "error", err)
			close(p.conn)
			return
		}
		// The handler's context ends when it returns, so the stream gets its own and the
		// handler stays until the stream is closed.
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		p.conn <- &streamConn{Conn: websocket.NetConn(ctx, ws, websocket.MessageBinary), done: done, cancel: cancel}
		close(p.conn)
		<-done
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" && validate != nil {
			validate(serve).ServeHTTP(w, r)
			return
		}
		serve.ServeHTTP(w, r)
	})
}

// admits reports whether a dial-back with claims may take a stream parked under d.
func admits(d DialBack, claims *auth.Claims) bool {
	if !d.TokenBound {
		return true
	}
	return d.BoundSubject != "" && claims != nil && claims.Subject == d.BoundSubject
}

// streamConn is a dial-back as a net.Conn. Writes are split so no message exceeds what the
// daemon reads, and Close ends the handler holding the WebSocket.
type streamConn struct {
	net.Conn
	once   sync.Once
	done   chan struct{}
	cancel context.CancelFunc
}

func (s *streamConn) Write(b []byte) (int, error) {
	written := 0
	for len(b) > 0 {
		n := min(len(b), maxTunnelWrite)
		m, err := s.Conn.Write(b[:n])
		written += m
		if err != nil {
			s.end()
			return written, err
		}
		b = b[n:]
	}
	return written, nil
}

func (s *streamConn) Read(b []byte) (int, error) {
	n, err := s.Conn.Read(b)
	if err != nil {
		s.end()
	}
	return n, err
}

func (s *streamConn) Close() error {
	s.end()
	return nil
}

// end closes the WebSocket, once, and lets its handler return.
func (s *streamConn) end() {
	s.once.Do(func() {
		_ = s.Conn.Close()
		s.cancel()
		close(s.done)
	})
}

// mintNonce is 32 random bytes, base64url: a bearer credential, not a correlation id.
func mintNonce() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
