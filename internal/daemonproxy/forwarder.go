// Package daemonproxy is the two proxies into a workspace daemon (the Java ContainerProxyRoute,
// AgentProxyRoute and DaemonForwarder): /workspaces/container/<workspace id>/… forwards verbatim
// to that workspace's daemon, /workspaces/agent/<agent id>/… to the daemon of the workspace the
// agent is placed in, mapped onto the daemon's own paths. Both reach the daemon only through
// its reverse tunnel, present the service's own bearer, and carry WebSocket upgrades as a raw
// byte pipe.
package daemonproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/refusal"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Messages the Java routes answer.
const (
	msgNoWorkspace   = "No workspace here."
	msgNotConnected  = "workspace daemon not connected"
	msgUnreachable   = "The workspace container is not reachable — try restarting the workspace container."
	msgLookupFailed  = "Workspace lookup failed."
	msgAuthRequired  = "Authentication required."
	msgNotYours      = "Not permitted to reach this workspace."
	msgMemoryFiles   = "The memory files of a project are not served here."
	msgAgentNotYours = "Not permitted to reach this agent."
	msgNoRoute       = "No such agent route"
	msgNoAgent       = "No agent here."
	msgMethod        = "Method not allowed"
	msgWaiting       = "The agent is waiting for a workspace"
	msgAgentLookup   = "Agent lookup failed."
	msgBodyTooLarge  = "Request body is too large"
)

// Roles that reach any workspace and any agent, whatever else they hold. Never the desk.
var anyRoles = []string{"qits:system", "qits:admin", "qits:admin-agent"}

// deskRoles read the GET routes of every agent.
var deskRoles = []string{"qits:desk", "qits:desk-admin"}

func hasAny(c *auth.Claims, roles []string) bool {
	for _, r := range roles {
		if c.HasRole(r) {
			return true
		}
	}
	return false
}

// EventAgentImagePitched is published when a versioned pitch is created for an agent image (qits-6204).
const EventAgentImagePitched = "AgentImagePitched"

// AgentImagePitched is the payload of EventAgentImagePitched. It carries only non-sensitive
// identifiers and flags — never the pitch note, HTML, or PNG bytes.
type AgentImagePitched struct {
	AgentID string `json:"agentId"`
	ImageID string `json:"imageId"`
	Version int    `json:"version"`
	HasHTML bool   `json:"hasHtml"`
}

// maxPitchResponseInspectBytes caps how much of a 201 pitch creation response is buffered to read
// its version and hasHtml fields before forwarding it unchanged to the caller.
const maxPitchResponseInspectBytes int64 = 64 << 10

// Proxies serves both routes.
type Proxies struct {
	host    *daemonhost.Host
	queries *store.Queries
	bus     app.Bus
	log     *slog.Logger
	tui     tuiState
}

// New returns the proxies of host's daemons, reading rows from db.
func New(host *daemonhost.Host, db store.DBTX, log *slog.Logger) *Proxies {
	if log == nil {
		log = slog.Default()
	}
	return &Proxies{host: host, queries: store.New(db), log: log}
}

// SetBus sets the event bus used for best-effort domain event announcements.
func (p *Proxies) SetBus(bus app.Bus) {
	p.bus = bus
}

func respond(w http.ResponseWriter, status int, msg string) {
	app.JSON(w, status, app.Problem{Message: msg})
}

type pitchEventTarget struct {
	agentID string
	imageID string
}

// forwardOptions tunes body limits, response hardening, and post-response hooks for mapped proxy routes.
type forwardOptions struct {
	maxBodyBytes   int64
	sandboxHTML    bool
	nosniffAsset   bool
	onPitchCreated *pitchEventTarget
}

// limitedBody enforces a streaming byte cap on a proxied request body and records when it trips.
type limitedBody struct {
	rc       io.ReadCloser
	limit    int64
	read     int64
	exceeded atomic.Bool
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.exceeded.Load() {
		return 0, &http.MaxBytesError{Limit: b.limit}
	}
	rem := b.limit - b.read
	if int64(len(p)) > rem+1 {
		p = p[:rem+1]
	}
	n, err := b.rc.Read(p)
	b.read += int64(n)
	if b.read > b.limit {
		b.exceeded.Store(true)
		return 0, &http.MaxBytesError{Limit: b.limit}
	}
	return n, err
}

func (b *limitedBody) Close() error { return b.rc.Close() }

// forward carries r verbatim to the workspace's daemon.
func (p *Proxies) forward(w http.ResponseWriter, r *http.Request, workspaceID int64, adhoc bool) {
	p.forwardTo(w, r, workspaceID, adhoc, nil, forwardOptions{})
}

// forwardMapped carries r to the daemon path a route mapped it to (path unescaped and escaped),
// with the inbound query.
func (p *Proxies) forwardMapped(w http.ResponseWriter, r *http.Request, workspaceID int64, adhoc bool, path, rawPath string, opts forwardOptions) {
	p.forwardTo(w, r, workspaceID, adhoc, &url.URL{Path: path, RawPath: rawPath, RawQuery: r.URL.RawQuery}, opts)
}

// forwardTo carries r to the workspace's daemon, at target's path and query when set, or
// answers why it cannot (DaemonForwarder.resolve and route). With no tunnel the row says which
// absence it is: no ACTIVE workspace is 404, otherwise 503.
func (p *Proxies) forwardTo(w http.ResponseWriter, r *http.Request, workspaceID int64, adhoc bool, target *url.URL, opts forwardOptions) {
	var bodyLimit *limitedBody
	if opts.maxBodyBytes > 0 {
		if r.ContentLength > opts.maxBodyBytes {
			respond(w, http.StatusRequestEntityTooLarge, msgBodyTooLarge)
			return
		}
		if r.Body != nil {
			bodyLimit = &limitedBody{rc: r.Body, limit: opts.maxBodyBytes}
			r = r.Clone(r.Context())
			r.Body = bodyLimit
		}
	}
	transport, err := p.host.Tunnels.Transport(r.Context(), workspaceID)
	if err != nil {
		_, err := p.queries.FindActiveWorkspace(r.Context(), workspaceID)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			respond(w, http.StatusNotFound, msgNoWorkspace)
		case err != nil:
			p.log.Warn("workspace daemon proxy lookup failed", "workspace", workspaceID, "error", err)
			respond(w, http.StatusBadGateway, msgLookupFailed)
		default:
			respond(w, http.StatusServiceUnavailable, msgNotConnected)
		}
		return
	}
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = daemonhost.DaemonAPIAuthority
			pr.Out.Host = daemonhost.DaemonAPIAuthority
			if target != nil {
				pr.Out.URL.Path = target.Path
				pr.Out.URL.RawPath = target.RawPath
				pr.Out.URL.RawQuery = target.RawQuery
			}
			// The daemon's bearer is the transport's to set, never the caller's.
			pr.Out.Header.Del("Authorization")
			if adhoc {
				withoutCookies(pr.Out.Header)
			}
		},
		ModifyResponse: func(res *http.Response) error {
			selectBearerProtocol(r.Header, res)
			if adhoc {
				withoutCookies(res.Header)
			}
			if res.StatusCode == http.StatusOK {
				if opts.sandboxHTML {
					res.Header.Set("Content-Security-Policy", "sandbox; default-src 'none'")
					res.Header.Set("X-Content-Type-Options", "nosniff")
					if res.Header.Get("Cache-Control") == "" {
						res.Header.Set("Cache-Control", "private, no-store")
					}
				} else if opts.nosniffAsset {
					res.Header.Set("X-Content-Type-Options", "nosniff")
					if res.Header.Get("Cache-Control") == "" {
						res.Header.Set("Cache-Control", "private, no-store")
					}
				}
			}
			if opts.onPitchCreated != nil && res.StatusCode == http.StatusCreated {
				p.announcePitchCreated(r.Context(), res, *opts.onPitchCreated)
			}
			return nil
		},
		// Streams (a command's log, a terminal) are written as they come. An upgrade is spliced
		// with io.Copy, whose writes block until the kernel takes them, so a slow caller holds
		// the copy and not the heap: no Java writeQueueFull gap here (qits-3605,
		// TestContainerASlowTLSReaderHoldsABound).
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			var maxErr *http.MaxBytesError
			if (bodyLimit != nil && bodyLimit.exceeded.Load()) || errors.As(err, &maxErr) {
				respond(w, http.StatusRequestEntityTooLarge, msgBodyTooLarge)
				return
			}
			if errors.Is(err, context.Canceled) {
				return
			}
			p.log.Debug("workspace daemon proxy failed", "workspace", workspaceID, "error", err)
			respond(w, http.StatusBadGateway, msgUnreachable)
		},
	}
	// Without full duplex the server closes the request body when the answer starts. The transport
	// may still be reading that body's end; the failed read makes it close the tunnel under the
	// answer (qits-4371). HTTP/2 is always full duplex. It fails only behind a middleware whose
	// writer has no Unwrap: the request still goes out, but its answer can be cut.
	if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
		p.log.Warn("workspace daemon proxy has no full duplex: an answer can be cut", "workspace", workspaceID, "error", err)
	}
	proxy.ServeHTTP(w, r)
}

const webSocketProtocol = "Sec-WebSocket-Protocol"

// selectBearerProtocol selects auth.WebSocketBearerMarker in res when the caller offers it and
// the daemon selected nothing. A browser offers its bearer so, and drops a connection whose
// answer selects none of its offers (qits-4791).
func selectBearerProtocol(offer http.Header, res *http.Response) {
	if res.StatusCode != http.StatusSwitchingProtocols || res.Header.Get(webSocketProtocol) != "" {
		return
	}
	if offersBearerProtocol(offer) {
		res.Header.Set(webSocketProtocol, auth.WebSocketBearerMarker)
	}
}

func offersBearerProtocol(offer http.Header) bool {
	for _, line := range offer.Values(webSocketProtocol) {
		for p := range strings.SplitSeq(line, ",") {
			if strings.TrimSpace(p) == auth.WebSocketBearerMarker {
				return true
			}
		}
	}
	return false
}

// isUpgrade reports whether r asks for a WebSocket.
func isUpgrade(r *http.Request) bool {
	for _, v := range r.Header.Values("Upgrade") {
		for _, token := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "websocket") {
				return true
			}
		}
	}
	return false
}

// refuse answers a refusal and has it logged with who was refused: subject and roles, never a
// credential.
func (p *Proxies) refuse(w http.ResponseWriter, r *http.Request, status int, msg string, c *auth.Claims, what string, id any) {
	subject, roles := "", []string(nil)
	if c != nil {
		subject, roles = c.Subject, c.Groups
	}
	refusal.Refuse(r, p.log, "the "+what+" proxy: "+msg, "subject", subject, "roles", strings.Join(roles, ","), what, fmt.Sprint(id))
	respond(w, status, msg)
}

// refuseInfo answers a routine refusal logged at INFO rather than WARN (qits-5517).
func (p *Proxies) refuseInfo(w http.ResponseWriter, r *http.Request, status int, msg string, c *auth.Claims, what string, id any) {
	subject, roles := "", []string(nil)
	if c != nil {
		subject, roles = c.Subject, c.Groups
	}
	refusal.RefuseInfo(r, p.log, "the "+what+" proxy: "+msg, "subject", subject, "roles", strings.Join(roles, ","), what, fmt.Sprint(id))
	respond(w, status, msg)
}

type restoredBody struct {
	io.Reader
	io.Closer
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// announcePitchCreated inspects a 201 pitch creation response without altering what the caller
// receives and publishes AgentImagePitched on a best-effort basis. Any read, parse, or publish
// failure is only logged so the 201 response is never affected.
func (p *Proxies) announcePitchCreated(ctx context.Context, res *http.Response, target pitchEventTarget) {
	if p.bus == nil || res.Body == nil {
		return
	}
	origBody := res.Body
	data, readErr := io.ReadAll(io.LimitReader(origBody, maxPitchResponseInspectBytes+1))
	if readErr != nil {
		res.Body = &restoredBody{
			Reader: io.MultiReader(bytes.NewReader(data), errReader{err: readErr}),
			Closer: origBody,
		}
		p.log.Warn("could not read created pitch response for event",
			"agent", target.agentID, "image", target.imageID, "error", readErr)
		return
	}
	if int64(len(data)) > maxPitchResponseInspectBytes {
		res.Body = &restoredBody{
			Reader: io.MultiReader(bytes.NewReader(data), origBody),
			Closer: origBody,
		}
		p.log.Warn("created pitch response exceeded inspection limit; skipping event",
			"agent", target.agentID, "image", target.imageID)
		return
	}
	_ = origBody.Close()
	res.Body = io.NopCloser(bytes.NewReader(data))

	var created struct {
		Version int  `json:"version"`
		HasHTML bool `json:"hasHtml"`
	}
	if err := json.Unmarshal(data, &created); err != nil || created.Version <= 0 {
		p.log.Warn("could not parse created pitch response for event",
			"agent", target.agentID, "image", target.imageID, "version", created.Version, "error", err)
		return
	}
	ev := eventstream.Event{
		Name:       EventAgentImagePitched,
		OccurredAt: time.Now().UTC(),
		Payload: AgentImagePitched{
			AgentID: target.agentID,
			ImageID: target.imageID,
			Version: created.Version,
			HasHTML: created.HasHTML,
		},
	}
	if _, err := p.bus.Publish(context.WithoutCancel(ctx), ev); err != nil {
		p.log.Warn("AgentImagePitched event was not published",
			"agent", target.agentID, "image", target.imageID, "version", created.Version, "error", err)
	}
}
