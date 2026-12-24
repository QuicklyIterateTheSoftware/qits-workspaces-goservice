// Package apitest helps the packages that serve operations of docs/openapi.yml
// to test them alone.
package apitest

import (
	"context"
	"net/http"
	"reflect"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
)

// Gate is the service's gate but for the readable ids, which it leaves as they
// are; the project of a caller's token has the slug lifecycletest.SlugOf.
func Gate(guard app.Guard) apicall.Gate {
	return api.Gate(guard, func(_ apicall.Operation, next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r = r.WithContext(desk.WithSlugs(r.Context(), func(_ context.Context, id string) string { return lifecycletest.SlugOf(id) }))
			next.ServeHTTP(w, calls.WithRequest(r))
		})
	})
}

// Failed is the 500 of a package's tests.
var Failed = calls.Failed(nil, "a request failed")

// Served are the operations that a package's API serves.
func Served(serves any) []api.Route {
	var out []api.Route
	for _, r := range api.Routes {
		id := r.Operation.ID
		if _, ok := reflect.TypeOf(serves).MethodByName(strings.ToUpper(id[:1]) + id[1:]); ok {
			out = append(out, r)
		}
	}
	return out
}
