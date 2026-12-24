package api_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// known are every role the Java service names; other is one it never
// admits.
var (
	known = []string{api.Admin, api.AdminAgent, api.DeskAdmin, api.Desk, api.Agent, api.System}
	other = "qits:ci-run"
)

// Every operation has roles the Java service knows, one row, and a path of the API.
func TestRoutesAreWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range api.Routes {
		if len(r.Roles) == 0 {
			t.Errorf("%s: no roles", r.Key())
		}
		for _, role := range r.Roles {
			if !slices.Contains(known, role) {
				t.Errorf("%s: unknown role %q", r.Key(), role)
			}
		}
		if seen[r.Key()] {
			t.Errorf("%s twice", r.Key())
		}
		seen[r.Key()] = true
		if r.Method == "" || !strings.HasPrefix(r.Path, "/workspaces/api/") {
			t.Errorf("%s: outside /workspaces/api", r.Key())
		}
	}
}

// served is a server of every operation behind its role check, each answering
// 418.
func served(t *testing.T) (*httptest.Server, *testkit.Idp) {
	idp := testkit.NewIdp(t)
	mux := http.NewServeMux()
	gate := api.Gate(idp.Validator(), apicall.Open)
	for _, r := range api.Routes {
		mux.Handle(r.Operation.Pattern, gate(r.Operation, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTeapot)
		})))
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, idp
}

func ask(t *testing.T, srv *httptest.Server, method, path, bearer string) int {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

var parameter = regexp.MustCompile(`\{[^}]*\}`)

// Every operation checks the caller as its Java controller does: no bearer or
// a bad one 401, a role it does not name 403, each role it names and
// qits:system let in.
func TestEveryRouteChecksItsRoles(t *testing.T) {
	srv, idp := served(t)
	bearers := map[string]string{other: idp.Mint(t, other)}
	for _, role := range known {
		bearers[role] = idp.Mint(t, role)
	}
	for _, r := range api.Routes {
		t.Run(r.Key(), func(t *testing.T) {
			path := parameter.ReplaceAllString(r.Path, "1")
			for _, bearer := range []string{"", "not-a-jwt"} {
				if code := ask(t, srv, r.Method, path, bearer); code != http.StatusUnauthorized {
					t.Errorf("the bearer %q: %d", bearer, code)
				}
			}
			for _, role := range append([]string{other}, known...) {
				want := http.StatusForbidden
				if role == api.System || slices.Contains(r.Roles, role) {
					want = http.StatusTeapot
				}
				if code := ask(t, srv, r.Method, path, bearers[role]); code != want {
					t.Errorf("%s: %d, want %d", role, code, want)
				}
			}
		})
	}
}

// A role check refuses with an empty body, as Quarkus does, and another method
// is refused, as JAX-RS does.
func TestRefusals(t *testing.T) {
	srv, idp := served(t)
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/workspaces/api/pins", nil)
	req.Header.Set("Authorization", "Bearer "+idp.Mint(t, other))
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if body, _ := io.ReadAll(res.Body); res.StatusCode != http.StatusForbidden || len(body) != 0 || res.Header.Get("Content-Type") != "" {
		t.Errorf("a role check's refusal: %d %q %v", res.StatusCode, body, res.Header)
	}
	if code := ask(t, srv, http.MethodPost, "/workspaces/api/pins", idp.Mint(t, api.System)); code != http.StatusMethodNotAllowed {
		t.Errorf("POST /pins: %d", code)
	}
}
