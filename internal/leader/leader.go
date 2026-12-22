// Package leader holds the one rule for who may reach an ad-hoc agent
// (qits-4755). It works on a person's own machine, so what gets to it, a
// terminal or a turn, is that person's or the platform's.
package leader

import (
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// CodeNotLeader refuses everyone else.
const CodeNotLeader = "ADHOC_NOT_LEADER"

// Leads tells whether the caller is the person who leads the ad-hoc workspace: no other admin, and
// no agent, desk or delegate with that person's subject.
func Leads(c *auth.Claims, w store.Workspace) bool {
	return c != nil && w.Adhoc && w.Leader != nil && strings.TrimSpace(*w.Leader) != "" && c.Subject == *w.Leader &&
		c.ContextKind == "" && len(c.Act) == 0
}

// Platform is a platform service.
func Platform(c *auth.Claims) bool { return c != nil && c.HasRole(auth.RoleSystem) }

// Refused is the answer to everyone else. what is "this agent" or "workspace ws-18".
func Refused(what string) error {
	return &lifecycle.Refusal{Status: http.StatusForbidden, Code: CodeNotLeader, Message: "Another person leads " + what + "."}
}
