package desk_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// registry knows one repository, of the project other.
type registry struct{}

func (registry) Find(context.Context, string) (lifecycle.Repository, bool, error) {
	return lifecycle.Repository{ProjectSlug: "other"}, true, nil
}

// Which desk is the platform's, by its token: the one whose project has the
// slug qits, and a delivery token without a project claim (qits-5426).
func TestThePlatformsDesk(t *testing.T) {
	const platformID, otherID, thirdID = "00000000-0000-4000-8000-0000000000c3", "00000000-0000-4000-8000-0000000000d4", "00000000-0000-4000-8000-0000000000e5"
	slugs := map[string]string{platformID: "qits", otherID: "other", thirdID: "third"}
	idp := testkit.NewIdp(t)
	full := []string{"qits:agent", "qits:desk", "qits:desk-admin"}
	kind := func(kind any) map[string]any { return map[string]any{"context_kind": kind} }
	of := func(project any) map[string]any {
		return map[string]any{"context_kind": "desk-delivery", "project": project}
	}
	for name, c := range map[string]struct {
		claims                   map[string]any
		roles                    []string
		platform, inOther, blind bool // blind: the platform's, also while no slug can be read
	}{
		"of qits":                        {of(platformID), full, true, true, false},
		"of qits, of any kind":           {map[string]any{"project": platformID}, full, true, true, false},
		"of qits, in a list":             {of([]string{thirdID, platformID}), full, true, true, false},
		"of the project":                 {of(otherID), full, false, true, false},
		"of a third project":             {of(thirdID), full, false, false, false},
		"of every project":               {of("*"), full, false, false, false},
		"of the slug":                    {of("qits"), full, false, false, false},
		"no claim":                       {kind("desk-delivery"), full, true, true, true},
		"no claim, qits:desk alone":      {kind("desk-delivery"), []string{"qits:desk"}, true, true, true},
		"a null claim":                   {of(nil), full, true, true, true},
		"an empty claim":                 {of(""), full, true, true, true},
		"a blank claim":                  {of(" "), full, true, true, true},
		"an empty list":                  {of([]string{}), full, false, false, false},
		"a list of a blank":              {of([]string{""}), full, false, false, false},
		"a number":                       {of(0), full, false, false, false},
		"false":                          {of(false), full, false, false, false},
		"no claim, another kind":         {kind("desk-session"), full, false, false, false},
		"no claim, no kind":              {nil, full, false, false, false},
		"no claim, desk-admin alone":     {kind("desk-delivery"), []string{"qits:agent", "qits:desk-admin"}, false, false, false},
		"no claim, an agent":             {kind("desk-delivery"), []string{"qits:agent"}, false, false, false},
		"no claim, an admin beside it":   {kind("desk-delivery"), append([]string{"qits:admin"}, full...), false, false, false},
		"no claim, an admin agent":       {kind("desk-delivery"), append([]string{"qits:admin-agent"}, full...), false, false, false},
		"no claim, the system beside it": {kind("desk-delivery"), append([]string{"qits:system"}, full...), false, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := idp.Validator().Middleware(c.roles...)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				ctx := desk.WithSlugs(r.Context(), func(_ context.Context, id string) string { return slugs[id] })
				got := [4]bool{desk.IsPlatform(ctx), desk.InProject(ctx, "other"), desk.InProject(ctx, otherID), desk.IsPlatform(r.Context())}
				if want := [4]bool{c.platform, c.inOther, c.inOther, c.blind}; got != want {
					t.Errorf("%v, want %v", got, want)
				}
				if got, want := desk.MayUse(ctx, registry{}, "r"), c.inOther || !desk.Bound(ctx); got != want {
					t.Errorf("may use a repository of the project: %v, want %v", got, want)
				}
				if desk.InProject(ctx, " ") {
					t.Error("in a project without a name")
				}
			}))
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.Header.Set("Authorization", "Bearer "+idp.MintWith(t, c.claims, c.roles...))
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Errorf("%d", w.Code)
			}
		})
	}
	if ctx := context.Background(); desk.IsPlatform(ctx) || desk.InProject(ctx, "other") {
		t.Error("a caller without claims is a desk")
	}
}
