package daemonproxy

import (
	"net/http"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// msgLeaderOnly refuses everyone else the way into a person's machine.
const msgLeaderOnly = "This workspace runs on a person's own machine; only that person may open it."

// leads tells whether the caller is the person who leads the ad-hoc workspace (qits-4755). Its
// container is on that person's machine, so no other person gets in, an admin neither: a terminal
// there is a shell on it, and what it answers would run in the other's browser session.
func leads(c *auth.Claims, w store.Workspace) bool {
	return w.Adhoc && w.Leader != nil && *w.Leader != "" && c.Subject == *w.Leader && c.ContextKind == "" && len(c.Act) == 0
}

// platform is a platform service, which reaches every daemon.
func platform(c *auth.Claims) bool { return c.HasRole(auth.RoleSystem) }

// withoutCookies keeps the caller's session from a person's machine, and that machine from
// setting one.
func withoutCookies(h http.Header) {
	h.Del("Cookie")
	h.Del("Set-Cookie")
}
