package daemonhost

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/refusal"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// acceptOptions are the daemon sockets' upgrade options. Origin is not checked, as Java checks
// none: a daemon's Vert.x client sends Origin https://<the host it dialled>, and behind the edge
// Host is the service's own address, so the check refused every TARGET daemon (qits-3342). The
// bearer and the nonce are what admit a daemon, never the Origin.
var acceptOptions = &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled, InsecureSkipVerify: true}

// ControlSocketPath is the control socket's route: a contract with the daemon, whose container
// is given ws://…/workspaces/daemon/<id> to dial.
const ControlSocketPath = "/workspaces/daemon/{id}"

// ContainerPrefix is the daemon proxy's path, and the address the daemon is told is its own:
// /workspaces/container/<workspace id>/….
const ContainerPrefix = "/workspaces/container/"

// DaemonAPIAuthority is the authority every call into a daemon presents (ContainerProxyPath.
// DAEMON_API_PORT): constant, whichever tunnel carries it.
const DaemonAPIAuthority = "localhost:13338"

// controlReadLimit bounds one control frame. A transcript chunk is up to 128 KiB of text before
// JSON escaping.
const controlReadLimit = 16 << 20

// ContainerBase is the daemon's own address for a workspace: /workspaces/container/<id>/.
func ContainerBase(workspaceID int64) string {
	return ContainerPrefix + strconv.FormatInt(workspaceID, 10) + "/"
}

// Host is the service's end of the daemon wire.
type Host struct {
	Registry *Registry
	Tunnels  *Tunnels
	Client   *Client

	queries *store.Queries
	token   string
	log     *slog.Logger
}

// New builds the host on the service's database. token is the bearer every call into a daemon
// presents (QITS_WORKSPACE_DAEMON_API_TOKEN). An ad-hoc workspace's daemon has its own instead.
func New(db store.DBTX, token string, log *slog.Logger) *Host {
	if log == nil {
		log = slog.Default()
	}
	h := &Host{queries: store.New(db), token: token, log: log}
	h.Registry = NewRegistry(log)
	h.Tunnels = NewTunnels(h.Registry, h.dialBack, log)
	h.Client = &Client{Tunnels: h.Tunnels}
	return h
}

// BoundSubject is the subject a workspace's own container presents (Workspace.boundSubject):
// its token's subject when the ACTIVE row holds a token, else "", which matches no caller.
func (h *Host) BoundSubject(ctx context.Context, workspaceID int64) (string, error) {
	w, err := h.queries.FindActiveWorkspace(ctx, workspaceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return BoundSubjectOf(w), nil
}

// BoundSubjectOf is a row's bound subject: its token subject when it holds a token.
func BoundSubjectOf(w store.Workspace) string {
	if w.CommissionedTokenID == nil || strings.TrimSpace(*w.CommissionedTokenID) == "" ||
		w.CommissionedTokenSubject == nil {
		return ""
	}
	return *w.CommissionedTokenSubject
}

// isLocalAdhoc reports whether w is an ad-hoc workspace leased on a person's own machine rather
// than placed on a cluster node via nodes-control (qits-6151).
func isLocalAdhoc(w store.Workspace) bool {
	return w.Adhoc && (w.Home == nil || *w.Home != apigen.WorkspaceHomeNodes.String())
}

// dialBack reads who may dial back for a workspace's streams, and the bearer its daemon wants. A
// workspace with no row or no token is nonce-only, as in Java.
//
// A local-leased ad-hoc workspace's daemon runs on a person's machine (qits-4755): it is only
// called while the row holds its token, and only with that workspace's own secret. A row that
// cannot be read may be one, so it opens no tunnel: the service's token must not go there. A
// node-placed ad-hoc workspace (home="nodes", qits-6151) runs on a cluster node with the service's
// daemon API token, like any other node-placed workspace.
func (h *Host) dialBack(ctx context.Context, workspaceID int64) (DialBack, error) {
	w, err := h.queries.GetWorkspace(ctx, workspaceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return DialBack{Bearer: h.token}, nil
	}
	if err != nil {
		return DialBack{}, err
	}
	subject := ""
	if w.Status == apigen.WorkspaceStatusActive.String() {
		subject = BoundSubjectOf(w)
	}
	if isLocalAdhoc(w) {
		own := daemonproto.V(w.DaemonApiToken)
		if subject == "" || own == "" {
			return DialBack{}, ErrNoTunnel
		}
		return DialBack{TokenBound: true, BoundSubject: subject, Bearer: own}, nil
	}
	if w.Status != apigen.WorkspaceStatusActive.String() || strings.TrimSpace(daemonproto.V(w.CommissionedTokenID)) == "" {
		return DialBack{Bearer: h.token}, nil
	}
	return DialBack{TokenBound: true, BoundSubject: subject, Bearer: h.token}, nil
}

// agentOnly reports whether the caller is judged as an agent: qits:agent without qits:system.
func agentOnly(c *auth.Claims) bool {
	return c != nil && c.HasRole(auth.RoleAgent) && !c.HasRole(auth.RoleSystem)
}

// tokenSubjectPrefix is the subject prefix of a commissioned token's JWT (tok-workspace-…).
const tokenSubjectPrefix = "tok-"

// socketExpiry is when a control socket opened with claims closes: its bearer's expiry, as
// Quarkus closes a socket "Authentication expired". A commissioned token's subject (a TARGET
// daemon dialling through the edge with a JWT that lives 300 seconds) keeps its socket past it,
// as Java's DaemonSocketBearerLifetime does: what cuts that daemon off is the row's token being
// deleted. Zero means no expiry.
func socketExpiry(c *auth.Claims) time.Time {
	if c == nil || c.ExpiresAt == nil || strings.HasPrefix(c.Subject, tokenSubjectPrefix) {
		return time.Time{}
	}
	return c.ExpiresAt.Time
}

// ControlSocket serves /workspaces/daemon/{id} (DaemonControlSocket and DaemonAgentBindingCheck)
// behind the route's role check (qits:system, qits:agent). An agent opens only the socket of the
// workspace its token is bound to; anything else is 403 before the upgrade.
func (h *Host) ControlSocket() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		segment := r.PathValue("id")
		if segment == "stream" {
			// The tunnel's prefix without a nonce, as DaemonStreamRoute answers it.
			refusal.Refuse(r, h.log, "the daemon tunnel: no nonce")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		id, parseErr := strconv.ParseInt(segment, 10, 64)
		claims := auth.ClaimsFrom(r.Context())
		if agentOnly(claims) {
			bound := ""
			if parseErr == nil {
				var err error
				if bound, err = h.BoundSubject(r.Context(), id); err != nil {
					h.log.Warn("could not read a workspace for its control socket", "workspace", id, "error", err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
			}
			if bound == "" || claims.Subject != bound {
				refusal.Refuse(r, h.log, "the control socket: the agent is not the identity bound to the workspace",
					"subject", claims.Subject, "bound", bound, "workspace", segment)
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
		ws, err := websocket.Accept(w, r, acceptOptions)
		if err != nil {
			refusal.Refuse(r, h.log, "the control socket: the WebSocket upgrade failed", "workspace", segment, "error", err)
			return
		}
		ws.SetReadLimit(controlReadLimit)
		ctx := r.Context()
		if parseErr != nil {
			// Not a workspace: the socket stays open and unregistered, as in Java.
			h.log.Warn("ignoring a workspace daemon connection on a non-numeric workspace id", "id", segment)
			for {
				if _, _, err := ws.Read(ctx); err != nil {
					return
				}
			}
		}
		c := h.Registry.register(id, ws)
		defer h.Registry.unregister(c)
		defer ws.CloseNow()
		if expiry := socketExpiry(claims); !expiry.IsZero() {
			// As Quarkus closes a socket whose identity expired (DaemonSocketBearerLifetime).
			t := time.AfterFunc(time.Until(expiry), func() {
				h.log.Info("closing a workspace daemon control socket: its bearer expired", "workspace", id)
				_ = ws.Close(websocket.StatusPolicyViolation, "Authentication expired")
			})
			defer t.Stop()
		}
		for {
			typ, data, err := ws.Read(ctx)
			if err != nil {
				return
			}
			if typ != websocket.MessageText {
				continue
			}
			m, err := daemonproto.Decode(data)
			if err != nil {
				h.log.Debug("dropped an undecodable workspace daemon frame", "workspace", id, "error", err)
				continue
			}
			h.Registry.onFrame(ctx, c, m)
		}
	})
}

// StreamRoute serves the dial-back, /workspaces/daemon/stream/<nonce>. validate checks a bearer
// when one is sent: the role guard's Middleware with no roles.
func (h *Host) StreamRoute(validate func(http.Handler) http.Handler) http.Handler {
	return h.Tunnels.StreamHandler(validate)
}
