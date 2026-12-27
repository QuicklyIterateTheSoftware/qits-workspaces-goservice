// Package desk is the delivery desk's binding to its own project (Java
// DeskBinding, qits-1493, qits-1596, qits-1621), for the routes of qits-3347.
//
// A caller holding qits:desk or qits:desk-admin, and none of qits:admin,
// qits:admin-agent and qits:system, is a bound desk: where a resource belongs
// to a project, that project must be the one its token's project claim names.
//
// One desk is not bound: the platform's delivery desk serves every project
// (IsPlatform, qits-5058). Its token names the project PlatformProject, or no
// project at all (qits-5426).
//
// An agent whose token names no project (AgentWithoutProject, qits-5427) reads
// the conversations of every project (ReadsConversations). No write asks for it.
package desk

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/golang-jwt/jwt/v5"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// The desk roles, and the roles that are never bound.
const (
	RoleDesk      = "qits:desk"
	RoleDeskAdmin = "qits:desk-admin"
)

var unbound = []string{auth.RoleAdmin, "qits:admin-agent", auth.RoleSystem}

// PlatformProject is the slug of the platform's own project.
const PlatformProject = lifecycle.PlatformProject

// The context_kinds that a rule here names.
const (
	// KindDelivery is that of a delivery desk's token.
	KindDelivery = "desk-delivery"
	// KindSession is that of a desk session's token.
	KindSession = "desk-session"
	// KindStanding is that of a project's long-running agent.
	KindStanding = "project-agent"
)

// agentKinds are the context_kinds of the agents that need no project claim
// (qits-5427). A token of another kind, or of none, is no agent without it.
var agentKinds = []string{"workspace", "workspace-admin", KindStanding, "named-agent", "refinement", KindSession}

type slugsKey struct{}

// WithSlugs is ctx in which a project is known by its slug: slugOf is that of
// the project with a UUID, by which the caller's token names its project, or ""
// when it cannot be told. It is asked at most once per id, when it matters.
func WithSlugs(ctx context.Context, slugOf func(ctx context.Context, id string) string) context.Context {
	return context.WithValue(ctx, slugsKey{}, sync.OnceValue(func() []string {
		var slugs []string
		c := auth.ClaimsFrom(ctx)
		if c == nil {
			return nil
		}
		for _, id := range claimValues(c.Raw, "project") {
			// Only an id as qits-projects writes it: a claim that is a slug or a name names no project.
			if !workids.IsUUID(id) || id != strings.ToLower(id) {
				continue
			}
			if slug := slugOf(ctx, id); slug != "" {
				slugs = append(slugs, slug)
			}
		}
		return slugs
	}))
}

// ofSlug tells whether the caller's token names the project with this slug.
func ofSlug(ctx context.Context, slug string) bool {
	slugs, ok := ctx.Value(slugsKey{}).(func() []string)
	return ok && slices.Contains(slugs(), slug)
}

// IsPlatform tells the platform's delivery desk: qits:desk (qits:desk-admin
// alone is none), bound (Bound), and a token that names the platform's own
// project, or a delivery token that names none (deliversForAll). While the
// project a token names is unknown, its desk is not the platform's.
func IsPlatform(ctx context.Context) bool {
	return HasAnyRole(ctx, RoleDesk) && Bound(ctx) &&
		(deliversForAll(auth.ClaimsFrom(ctx).Raw) || ofSlug(ctx, PlatformProject))
}

// deliversForAll tells the token of the platform's desk that names no project: it
// has no project claim and its context_kind is KindDelivery.
func deliversForAll(raw string) bool {
	claims, ok := withoutProject(raw)
	return ok && claims["context_kind"] == KindDelivery
}

// withoutProject are the claims of a token that has no project claim: it is
// absent, null or blank. A claim of another type, an empty list too, is a claim.
func withoutProject(raw string) (jwt.MapClaims, bool) {
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(raw, claims); err != nil {
		return nil, false
	}
	return claims, unsaid(claims["project"])
}

// unsaid tells a claim that is absent, null or blank.
func unsaid(claim any) bool {
	text, isText := claim.(string)
	return claim == nil || isText && strings.TrimSpace(text) == ""
}

// oneAgent is false for a token whose claims agent and agent_id name two
// agents: it is nobody's.
func oneAgent(claims jwt.MapClaims) bool {
	if unsaid(claims["agent"]) || unsaid(claims["agent_id"]) {
		return true
	}
	agent, ok := claims["agent"].(string)
	id, isText := claims["agent_id"].(string)
	return ok && isText && strings.EqualFold(strings.TrimSpace(agent), strings.TrimSpace(id))
}

// AgentWithoutProject tells an agent whose token names no project (qits-5427):
// it holds qits:agent, no desk role and no role that is never bound, its
// context_kind is one of agentKinds, and it names one agent at most.
func AgentWithoutProject(ctx context.Context) bool {
	if !HasAnyRole(ctx, auth.RoleAgent) || HasAnyRole(ctx, RoleDesk, RoleDeskAdmin) || Unbound(ctx) {
		return false
	}
	claims, ok := withoutProject(auth.ClaimsFrom(ctx).Raw)
	kind, _ := claims["context_kind"].(string)
	return ok && slices.Contains(agentKinds, kind) && oneAgent(claims)
}

// StandingWithoutProject tells a project's long-running agent among them.
func StandingWithoutProject(ctx context.Context) bool {
	return AgentWithoutProject(ctx) && auth.ClaimsFrom(ctx).ContextKind == KindStanding
}

// ReadsConversations tells who reads the sessions and transcripts of every
// project's agents: a role that is never bound, and an agent without a project.
// Everybody else reads those InProject.
func ReadsConversations(ctx context.Context) bool { return Unbound(ctx) || AgentWithoutProject(ctx) }

// HoldsPlatformWaits tells a desk whose token names no project: its own waits are
// those of the platform's desk. It is that desk (IsPlatform), or a desk session.
// What such a desk may do with them is decided by its roles, as for any desk.
func HoldsPlatformWaits(ctx context.Context) bool {
	c := auth.ClaimsFrom(ctx)
	if c == nil {
		return false
	}
	claims, ok := withoutProject(c.Raw)
	return ok && oneAgent(claims) && (IsPlatform(ctx) || claims["context_kind"] == KindSession && !Unbound(ctx))
}

// OwnProject is the refusal of a desk acting outside its project.
const OwnProject = "The delivery desk may act only within its own project."

// Bound tells whether the caller is a desk bound to its project.
func Bound(ctx context.Context) bool {
	c := auth.ClaimsFrom(ctx)
	if c == nil {
		return false
	}
	return (c.HasRole(RoleDesk) || c.HasRole(RoleDeskAdmin)) && !slices.ContainsFunc(unbound, c.HasRole)
}

// Unbound tells whether the caller holds a role that reads every project.
// Where agents are admitted beside the desk, bind every caller this is false
// for: a role nobody thought of is then bound too.
func Unbound(ctx context.Context) bool { return HasAnyRole(ctx, unbound...) }

// InProject tells whether the caller's token names project, a slug or a UUID,
// in its project claim, or is the platform's desk's. An empty project matches
// nothing: the binding fails closed.
func InProject(ctx context.Context, project string) bool {
	c := auth.ClaimsFrom(ctx)
	if c == nil || strings.TrimSpace(project) == "" {
		return false
	}
	if workids.IsUUID(project) {
		return slices.Contains(claimValues(c.Raw, "project"), project) || IsPlatform(ctx)
	}
	return ofSlug(ctx, project) || IsPlatform(ctx)
}

// claimValues are the texts of the validated token's claim name: one, or those
// of a list.
func claimValues(raw, name string) []string {
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(raw, claims); err != nil {
		return nil
	}
	switch v := claims[name].(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, e := range v {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// HasAnyRole tells whether the caller holds one of roles.
func HasAnyRole(ctx context.Context, roles ...string) bool {
	c := auth.ClaimsFrom(ctx)
	return c != nil && slices.ContainsFunc(roles, c.HasRole)
}

// Finder looks a repository up. lifecycle.Repositories is one.
type Finder interface {
	Find(ctx context.Context, id string) (lifecycle.Repository, bool, error)
}

// MayUse tells whether the caller may read or change something of the
// repository: anyone who is not a bound desk, and a bound desk only when the
// registry answers, knows the repository, and puts it in the desk's
// project. Every other case fails closed, so also while qits-projects cannot
// tell the project. Check the repository of the row
// actually read or changed, never one a request names beside it.
func MayUse(ctx context.Context, repos Finder, repoID string) bool {
	if !Bound(ctx) {
		return true
	}
	if strings.TrimSpace(repoID) == "" || repos == nil {
		return false
	}
	repo, found, err := repos.Find(ctx, repoID)
	return err == nil && found && InProject(ctx, repo.ProjectSlug)
}
