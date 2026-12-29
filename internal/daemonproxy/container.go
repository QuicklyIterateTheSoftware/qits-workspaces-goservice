package daemonproxy

import (
	"errors"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/leader"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/refusal"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Container serves /workspaces/container/<workspace id>/… (ContainerProxyRoute), behind the
// route's role check. It forwards verbatim: the daemon receives the whole path and query, and
// knows the prefix is its own address.
//
// qits:system, qits:admin and qits:admin-agent reach any workspace. A qits:agent caller reaches
// a workspace it is bound to: its subject is the ACTIVE row's bound subject, or the token
// subject of a live agent placed in it. Anyone else is 403; the desk never gets here. An ad-hoc
// workspace opens only for its leader, qits:system and its own agents (leader.Leads). A project's
// memory files are nobody's to reach here (memoryFiles).
func (p *Proxies) Container() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.EscapedPath(), daemonhost.ContainerPrefix)
		first, _, _ := strings.Cut(rest, "/")
		id, err := strconv.ParseInt(first, 10, 64)
		if first == "" || err != nil {
			// Not a workspace at all: the same 404 an unknown one gets, with no row read.
			respond(w, http.StatusNotFound, msgNoWorkspace)
			return
		}
		claims := auth.ClaimsFrom(r.Context())
		if claims == nil {
			refusal.Refuse(r, p.log, "the proxy: "+msgAuthRequired)
			respond(w, http.StatusUnauthorized, msgAuthRequired)
			return
		}
		if memoryFiles(r.URL.Path) {
			p.refuseInfo(w, r, http.StatusForbidden, msgMemoryFiles, claims, "workspace", id)
			return
		}
		row, err := p.queries.FindActiveWorkspace(r.Context(), id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			p.log.Warn("workspace daemon proxy lookup failed", "workspace", id, "error", err)
			respond(w, http.StatusBadGateway, msgLookupFailed)
			return
		}
		anyone, notYours := hasAny(claims, anyRoles), msgNotYours
		if row.Adhoc {
			anyone, notYours = leader.Platform(claims) || leader.Leads(claims, row), msgLeaderOnly
		}
		if !anyone {
			if !claims.HasRole(auth.RoleAgent) || strings.TrimSpace(claims.Subject) == "" {
				p.refuse(w, r, http.StatusForbidden, notYours, claims, "workspace", id)
				return
			}
			switch bound, err := p.bound(r, id, claims.Subject); {
			case errors.Is(err, pgx.ErrNoRows):
				respond(w, http.StatusNotFound, msgNoWorkspace)
				return
			case err != nil:
				p.log.Warn("workspace daemon proxy binding failed", "workspace", id, "error", err)
				respond(w, http.StatusBadGateway, msgLookupFailed)
				return
			case !bound:
				p.refuse(w, r, http.StatusForbidden, notYours, claims, "workspace", id)
				return
			}
		}
		p.forward(w, r, id, row.Adhoc)
	})
}

// memoryFiles tells whether a path, unescaped, is the daemon's memory-files or below it (qits-5408): only
// this service calls those, over the tunnel (internal/projectmemory). It reads the path as any router might:
// cleaned of empty, "." and ".." segments, wherever they were escaped, and in any case.
func memoryFiles(unescaped string) bool {
	rest := strings.TrimPrefix(path.Clean(unescaped), daemonhost.ContainerPrefix)
	_, rest, _ = strings.Cut(rest, "/")
	first, _, _ := strings.Cut(rest, "/")
	return strings.EqualFold(first, "memory-files")
}

// bound reports whether subject is bound to the workspace; pgx.ErrNoRows when there is no
// ACTIVE workspace.
func (p *Proxies) bound(r *http.Request, workspaceID int64, subject string) (bool, error) {
	row, err := p.queries.FindActiveWorkspace(r.Context(), workspaceID)
	if err != nil {
		return false, err
	}
	if b := daemonhost.BoundSubjectOf(row); b != "" && b == subject {
		return true, nil
	}
	return p.queries.ExistsLiveAgentWithTokenSubject(r.Context(),
		store.ExistsLiveAgentWithTokenSubjectParams{WorkspaceID: workspaceID, Subject: subject})
}
