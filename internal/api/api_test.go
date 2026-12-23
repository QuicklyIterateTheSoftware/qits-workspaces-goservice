package api_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// The number of routes per Java controller. A route added or lost in a
// table fails here first.
var wantCounts = map[string]int{
	"WorkspaceController":                 9,
	"WorkspaceEventsController":           1,
	"AgentController":                     13,
	"AdhocController":                     7, // not a Java one (qits-4755, qits-4990)
	"ProjectAgentController":              3, // not a Java one (qits-4851)
	"AgentDispatchController":             5,
	"WaitController":                      3, // not a Java one (qits-4517)
	"AgentWaitController":                 3,
	"DeskWaitController":                  3,
	"ProjectAgentWaitController":          3,
	"WorkspacePromptDraftController":      3,
	"WorkspacePromptAttachmentController": 5,
	"BranchController":                    2,
	"BranchResolutionController":          1,
	"GcController":                        1,
	"WorkspaceHistoryController":          5,
	"WorkItemWorkspacesController":        2,
	"PinsController":                      1,
	"CaptureResource":                     1,
	"GlobalEventsController":              1,
	"TechnicalProcessEventsController":    1,
	"DaemonControlSocket, DaemonStreamRoute, ContainerProxyRoute, AgentProxyRoute": 4,
}

// roles are every role the Java service names, and one it never admits.
var (
	known = []string{api.Admin, api.AdminAgent, api.DeskAdmin, api.Desk, api.Agent, api.System}
	other = "qits:ci-run"
)

// The daemon task's routes are the implemented ones.
func TestImplementedRoutesAreTheDaemonTasks(t *testing.T) {
	for _, table := range api.Tables {
		for _, r := range table.Routes {
			if slices.Contains(implementedRoutes, r.Pattern()) != (r.Task == "qits-3342") {
				t.Errorf("%s: task %s", r.Pattern(), r.Task)
			}
		}
	}
}

func TestTablesHoldEveryJavaRoute(t *testing.T) {
	total := 0
	for _, table := range api.Tables {
		want, ok := wantCounts[table.Name]
		if !ok {
			t.Errorf("table %q is not expected", table.Name)
		}
		if len(table.Routes) != want {
			t.Errorf("%s: %d routes, want %d", table.Name, len(table.Routes), want)
		}
		total += len(table.Routes)
	}
	if len(api.Tables) != len(wantCounts) || total != 77 {
		t.Errorf("%d tables and %d routes, want %d and 77", len(api.Tables), total, len(wantCounts))
	}
}

var task = regexp.MustCompile(`^qits-33(4[0-9]|5[0-9])$|^qits-4755$|^qits-4851$`)

// Every route has a task of the epic, roles the Java service knows (or is
// the one anonymous route), and a pattern no other route has.
func TestRoutesAreWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for _, table := range api.Tables {
		for _, r := range table.Routes {
			if !task.MatchString(r.Task) {
				t.Errorf("%s: task %q", r.Pattern(), r.Task)
			}
			if r.Anonymous != (len(r.Roles) == 0) {
				t.Errorf("%s: anonymous %v with roles %v", r.Pattern(), r.Anonymous, r.Roles)
			}
			for _, role := range r.Roles {
				if !slices.Contains(known, role) {
					t.Errorf("%s: unknown role %q", r.Pattern(), role)
				}
			}
			if seen[r.Pattern()] {
				t.Errorf("%s twice", r.Pattern())
			}
			seen[r.Pattern()] = true
			if !strings.HasPrefix(r.Path, "/workspaces/") {
				t.Errorf("%s: outside /workspaces", r.Pattern())
			}
		}
	}
}

// path fills a route's parameters; a subtree gets a path below it.
func path(r api.Route) string {
	p := regexp.MustCompile(`\{[^}]*\}`).ReplaceAllString(r.Path, "1")
	if strings.HasSuffix(p, "/") {
		p += "1/x"
	}
	return p
}

func method(r api.Route) string {
	if r.Method == "" {
		return http.MethodGet
	}
	return r.Method
}

// The routes implemented so far, by pattern. Their handlers have tests of
// their own (internal/daemonproxy); here a stub stands in, to show the role
// check lets the caller through to it.
var implementedRoutes = []string{
	"/workspaces/daemon/{id}", "/workspaces/daemon/stream/",
	"/workspaces/container/", "/workspaces/agent/",
}

const reached = "reached the handler"

func stubs() map[string]http.Handler {
	h := map[string]http.Handler{}
	for _, p := range implementedRoutes {
		h[p] = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, reached)
		})
	}
	return h
}

// Every route checks the caller as its Java controller does: no bearer 401,
// a role it does not name 403, each role it names and qits:system reach the
// route: its handler, or 501 with a body naming its task. The anonymous
// stream tunnel is reached by anyone.
func TestEveryRouteChecksItsRoles(t *testing.T) {
	idp := testkit.NewIdp(t)
	mux := http.NewServeMux()
	api.Register(mux, idp.Validator(), stubs(), api.Tables...)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	bearers := map[string]string{other: idp.Mint(t, other)}
	for _, role := range known {
		bearers[role] = idp.Mint(t, role)
	}
	do := func(t *testing.T, r api.Route, bearer string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest(method(r), srv.URL+path(r), nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, body
	}
	implemented := func(t *testing.T, r api.Route, who string, code int, body []byte) {
		t.Helper()
		if slices.Contains(implementedRoutes, r.Pattern()) {
			if code != http.StatusOK || string(body) != reached {
				t.Errorf("%s as %s: %d %s", r.Pattern(), who, code, body)
			}
			return
		}
		var p app.Problem
		if code != http.StatusNotImplemented || json.Unmarshal(body, &p) != nil ||
			p.Code != "NOT_IMPLEMENTED" || !strings.Contains(p.Message, r.Task) {
			t.Errorf("%s as %s: %d %s", r.Pattern(), who, code, body)
		}
	}

	for _, table := range api.Tables {
		for _, r := range table.Routes {
			t.Run(r.Pattern(), func(t *testing.T) {
				if r.Anonymous {
					code, body := do(t, r, "")
					implemented(t, r, "anonymous", code, body)
					return
				}
				if code, _ := do(t, r, ""); code != http.StatusUnauthorized {
					t.Errorf("no bearer: %d", code)
				}
				if code, _ := do(t, r, "not-a-jwt"); code != http.StatusUnauthorized {
					t.Errorf("a bad bearer: %d", code)
				}
				for _, role := range append([]string{other}, known...) {
					code, body := do(t, r, bearers[role])
					switch {
					case role == api.System || slices.Contains(r.Roles, role):
						implemented(t, r, role, code, body)
					case code != http.StatusForbidden:
						t.Errorf("%s: %d, want 403", role, code)
					}
				}
			})
		}
	}
}

// A route with a method refuses the others, as JAX-RS does.
func TestOtherMethodsAreRefused(t *testing.T) {
	idp := testkit.NewIdp(t)
	mux := http.NewServeMux()
	api.Register(mux, idp.Validator(), nil, api.Tables...)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/workspaces/api/pins", nil)
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /pins: %d", res.StatusCode)
	}
}
