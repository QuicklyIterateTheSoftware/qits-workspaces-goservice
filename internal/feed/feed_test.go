package feed_test

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api/apitest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/feed"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func served(t *testing.T, f *feed.Feed) (url string, idp *testkit.Idp) {
	idp = testkit.NewIdp(t)
	mux := http.NewServeMux()
	apigen.RegisterLiveController(mux, feed.API{Feed: f, Log: quiet}, apitest.Gate(idp.Validator()), apitest.Failed)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL + "/workspaces/api/live", idp
}

func get(t *testing.T, url, bearer string) *http.Response {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	return res
}

func next(t *testing.T, lines *bufio.Scanner) string {
	t.Helper()
	for lines.Scan() {
		if data, ok := strings.CutPrefix(lines.Text(), "data:"); ok {
			return data
		}
	}
	return "<eof>"
}

// The stream is for whoever may list the agents, and for nobody else: listAgents
// shows each of these roles every agent.
func TestTheStreamIsForWhoeverListsTheAgents(t *testing.T) {
	f := feed.New(t.Context(), quiet)
	url, idp := served(t, f)
	roles := func(id string) (roles []string) {
		for _, r := range api.Routes {
			if r.Operation.ID == id {
				roles = r.Roles
			}
		}
		return roles
	}
	if live, list := roles("streamLive"), roles("listAgents"); len(list) == 0 || strings.Join(live, " ") != strings.Join(list, " ") {
		t.Fatalf("the roles of the stream %v, of the list %v", live, list)
	}
	for _, role := range []string{api.Desk, "qits:ci-run"} {
		if res := get(t, url, idp.Mint(t, role)); res.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %d", role, res.StatusCode)
		}
	}
	res := get(t, url, idp.Mint(t, api.Agent))
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("%d %v", res.StatusCode, res.Header)
	}
	lines := bufio.NewScanner(res.Body)
	if got := next(t, lines); got != `{"kind":"ready"}` {
		t.Fatalf("first %s", got)
	}
	f.AgentsChanged("a-1", "", "a-2")
	if got := next(t, lines); got != `{"kind":"agents","ids":["a-1","a-2"]}` {
		t.Fatalf("then %s", got)
	}
}

// The stream ends with the caller's token and with the service.
func TestTheStreamEnds(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	url, idp := served(t, feed.New(ctx, quiet))
	short := bufio.NewScanner(get(t, url, idp.MintWith(t, map[string]any{"exp": time.Now().Add(2 * time.Second).Unix()}, api.Admin)).Body)
	long := bufio.NewScanner(get(t, url, idp.Mint(t, api.Admin)).Body)
	for _, lines := range []*bufio.Scanner{short, long} {
		if got := next(t, lines); got != `{"kind":"ready"}` {
			t.Fatalf("first %s", got)
		}
	}
	if got := next(t, short); got != "<eof>" {
		t.Fatalf("after its token expired: %s", got)
	}
	stop()
	if got := next(t, long); got != "<eof>" {
		t.Fatalf("after the service stopped: %s", got)
	}
	if res := get(t, url, idp.Mint(t, api.Admin)); res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("a stopping service: %d", res.StatusCode)
	}
}

// Without a feed nobody is told, and the door says that there is no stream.
func TestWithoutAFeed(t *testing.T) {
	var none *feed.Feed
	none.AgentsChanged("a-1")
	url, idp := served(t, nil)
	if res := get(t, url, idp.Mint(t, api.Admin)); res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("%d", res.StatusCode)
	}
}
