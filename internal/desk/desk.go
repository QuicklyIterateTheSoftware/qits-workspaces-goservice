// Package desk is the delivery desk's binding to its own project (Java
// DeskBinding, qits-1493, qits-1596, qits-1621), for the routes of qits-3347.
//
// A caller holding qits:desk or qits:desk-admin, and none of qits:admin,
// qits:admin-agent and qits:system, is a bound desk: where a resource belongs
// to a project, that project must be the one its token's project claim names.
//
// One desk is not bound: the platform's delivery desk, that of the project
// PlatformProject, serves every project (IsPlatform, qits-5058).
package desk

import (
	"context"
	"slices"
	"strings"

	"github.com/golang-jwt/jwt/v5"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

// The desk roles, and the roles that are never bound.
const (
	RoleDesk      = "qits:desk"
	RoleDeskAdmin = "qits:desk-admin"
)

var unbound = []string{auth.RoleAdmin, "qits:admin-agent", auth.RoleSystem}

// PlatformProject is the slug of the platform's own project.
const PlatformProject = "qits"

type platformKey struct{}

// WithPlatform is ctx with the id of the platform's own project; the caller
// leaves it out when it cannot be read.
func WithPlatform(ctx context.Context, projectID string) context.Context {
	return context.WithValue(ctx, platformKey{}, projectID)
}

// IsPlatform tells the platform's delivery desk: qits:desk (qits:desk-admin
// alone is none), bound (Bound), and a token that names the platform's own
// project. While that project is unknown no desk is the platform's.
func IsPlatform(ctx context.Context) bool {
	id, _ := ctx.Value(platformKey{}).(string)
	c := auth.ClaimsFrom(ctx)
	return id != "" && c != nil && c.HasRole(RoleDesk) && Bound(ctx) && claimMatches(c.Raw, "project", id)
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

// InProject tells whether the caller's token names project in its project
// claim, or is the platform's desk's. An empty project matches nothing: the
// binding fails closed.
func InProject(ctx context.Context, project string) bool {
	c := auth.ClaimsFrom(ctx)
	if c == nil || strings.TrimSpace(project) == "" {
		return false
	}
	return claimMatches(c.Raw, "project", project) || IsPlatform(ctx)
}

// claimMatches tells whether the validated token's claim name is value, or
// holds it.
func claimMatches(raw, name, value string) bool {
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(raw, claims); err != nil {
		return false
	}
	switch v := claims[name].(type) {
	case string:
		return v == value
	case []any:
		for _, e := range v {
			if s, ok := e.(string); ok && s == value {
				return true
			}
		}
	}
	return false
}

// HasAnyRole tells whether the caller holds one of roles.
func HasAnyRole(ctx context.Context, roles ...string) bool {
	c := auth.ClaimsFrom(ctx)
	return c != nil && slices.ContainsFunc(roles, c.HasRole)
}

// Finder looks a repository up with its project's UUID, which a token's claim
// names. lifecycle.Repositories is one.
type Finder interface {
	FindWithProject(ctx context.Context, id string) (lifecycle.RepositoryWithProject, bool, error)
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
	repo, found, err := repos.FindWithProject(ctx, repoID)
	return err == nil && found && InProject(ctx, repo.ProjectID)
}
