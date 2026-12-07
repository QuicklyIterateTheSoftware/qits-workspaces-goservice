// Package desk is the delivery desk's binding to its own project (Java
// DeskBinding, qits-1493, qits-1596, qits-1621), for the routes of qits-3347.
//
// A caller holding qits:desk or qits:desk-admin, and none of qits:admin,
// qits:admin-agent and qits:system, is a bound desk: where a resource belongs
// to a project, that project must be the one its token's project claim names.
package desk

import (
	"net/http"
	"slices"
	"strings"

	"github.com/golang-jwt/jwt/v5"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// The desk roles, and the roles that are never bound.
const (
	RoleDesk      = "qits:desk"
	RoleDeskAdmin = "qits:desk-admin"
)

var unbound = []string{auth.RoleAdmin, "qits:admin-agent", auth.RoleSystem}

// OwnProject is the refusal of a desk acting outside its project.
const OwnProject = "The delivery desk may act only within its own project."

// Bound tells whether the caller is a desk bound to its project.
func Bound(r *http.Request) bool {
	c := auth.ClaimsFrom(r.Context())
	if c == nil {
		return false
	}
	return (c.HasRole(RoleDesk) || c.HasRole(RoleDeskAdmin)) && !slices.ContainsFunc(unbound, c.HasRole)
}

// InProject tells whether the caller's token names project in its project
// claim. An empty project matches nothing: the binding fails closed.
func InProject(r *http.Request, project string) bool {
	c := auth.ClaimsFrom(r.Context())
	if c == nil || strings.TrimSpace(project) == "" {
		return false
	}
	return claimMatches(c.Raw, "project", project)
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
func HasAnyRole(r *http.Request, roles ...string) bool {
	c := auth.ClaimsFrom(r.Context())
	return c != nil && slices.ContainsFunc(roles, c.HasRole)
}
