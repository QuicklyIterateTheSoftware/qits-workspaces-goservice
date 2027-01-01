package ingress

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// Without a gate and CORS the handler is the service's own.
func TestWrapWithNothingIsTheHandler(t *testing.T) {
	rec := httptest.NewRecorder()
	r := httptest.NewRequest("OPTIONS", "/workspaces/api/workspaces", nil)
	r.Header.Set("Origin", "https://projects.qits.example.test")
	r.Header.Set("Access-Control-Request-Method", "GET")
	Wrap(http.NotFoundHandler(), Options{}).ServeHTTP(rec, r)
	if rec.Code != http.StatusNotFound || rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
}

// The gate lets health and the API document through on an exact path, and
// the stream tunnel below its prefix, on a clean path only; everything else
// needs a credential.
func TestOnlyTheOpenPathsPassTheGateAnonymously(t *testing.T) {
	served := 0
	h := Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { served++ }),
		Options{Gate: &auth.Normalizer{Validator: &auth.Validator{IdpURL: "http://127.0.0.1:1/idp"}}})
	for path, passes := range map[string]bool{
		"/workspaces/q/health":                        true,
		"/workspaces/q/health/live":                   true,
		"/workspaces/q/health/ready":                  true,
		"/workspaces/q/health/started":                true,
		"/workspaces/q/openapi":                       true,
		"/workspaces/daemon/stream/abc123":            true,
		"/workspaces/sign-in/abc123":                  true,
		"/workspaces/sign-in/":                        false,
		"/workspaces/sign-in/../api/workspaces":       false,
		"/workspaces/sign-in/%2e%2e/api/workspaces":   false,
		"/workspaces/sign-in%2F..%2Fapi":              false,
		"/workspaces/daemon/stream/../7":              false,
		"/workspaces/daemon/stream%2F..%2F7":          false,
		"/workspaces/daemon/streamx/abc":              false,
		"/workspaces/daemon/7":                        false,
		"/workspaces/q/health/live/x":                 false,
		"/workspaces/api/workspaces":                  false,
		"/workspaces/container/7/files":               false,
		"/workspaces/agent/00000000-0000-0000-0000-1": false,
	} {
		served = 0
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if (served == 1) != passes || (!passes && rec.Code != http.StatusUnauthorized) {
			t.Errorf("%s: served %d, code %d", path, served, rec.Code)
		}
	}

	// OpenPrefixes also bypass the JWT gate when carrying a non-JWT single-use bearer token,
	// while stripping any spoofed X-Qits-* headers.
	var gotAuth, gotSpoofed string
	openHandler := Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotSpoofed = r.Header.Get("X-Qits-User")
		w.WriteHeader(http.StatusOK)
	}), Options{Gate: &auth.Normalizer{Validator: &auth.Validator{IdpURL: "http://127.0.0.1:1/idp"}}})
	req := httptest.NewRequest("GET", "/workspaces/sign-in/abc123", nil)
	req.Header.Set("Authorization", "Bearer single-use-non-jwt-token")
	req.Header.Set("X-Qits-User", "spoofed")
	rec := httptest.NewRecorder()
	openHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gotAuth != "Bearer single-use-non-jwt-token" || gotSpoofed != "" {
		t.Fatalf("sign-in open prefix: code=%d auth=%q spoofed=%q", rec.Code, gotAuth, gotSpoofed)
	}
}

func TestOriginPoliciesForCORSAndWebSocketBearer(t *testing.T) {
	const domain = "example.test"
	idp := testkit.NewIdp(t)
	token := idp.Mint(t, "qits:admin")

	var served int
	var gotAuth string
	h := Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served++
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}), Options{
		Gate:   &auth.Normalizer{Validator: idp.Validator()},
		CORS:   true,
		Domain: domain,
	})

	newWSReq := func(path, origin string) *http.Request {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Origin", origin)
		r.Header.Set("Sec-WebSocket-Protocol", auth.WebSocketBearerMarker+", "+token)
		return r
	}

	wsPaths := []string{
		"/workspaces/agent/00000000-0000-0000-0000-000000000001/terminal",
		"/workspaces/agent/00000000-0000-0000-0000-000000000001/audio",
	}

	t.Run("private sibling project subdomains get bearer-only CORS and WS bearer admission", func(t *testing.T) {
		for _, origin := range []string{
			"https://shop." + domain,
			"https://app.shop." + domain,
		} {
			// Preflight OPTIONS answered before the gate, without credentials.
			served = 0
			pre := httptest.NewRecorder()
			req := httptest.NewRequest("OPTIONS", "/workspaces/api/agents?state=ACTIVE", nil)
			req.Header.Set("Origin", origin)
			req.Header.Set("Access-Control-Request-Method", "GET")
			req.Header.Set("Access-Control-Request-Headers", "authorization")
			h.ServeHTTP(pre, req)
			if pre.Code != http.StatusNoContent || served != 0 {
				t.Errorf("%s preflight: code=%d served=%d", origin, pre.Code, served)
			}
			if got := pre.Header().Get("Access-Control-Allow-Origin"); got != origin {
				t.Errorf("%s preflight ACAO=%q, want %q", origin, got, origin)
			}
			if got := pre.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Errorf("%s preflight ACAC=%q, want empty", origin, got)
			}
			if !strings.Contains(pre.Header().Get("Vary"), "Origin") {
				t.Errorf("%s preflight Vary=%q, want Origin", origin, pre.Header().Get("Vary"))
			}

			// Bearer GET echoes ACAO without ACAC.
			served, gotAuth = 0, ""
			rec := httptest.NewRecorder()
			req = httptest.NewRequest("GET", "/workspaces/api/agents?state=ACTIVE", nil)
			req.Header.Set("Origin", origin)
			req.Header.Set("Authorization", "Bearer "+token)
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || served != 1 || gotAuth != "Bearer "+token {
				t.Errorf("%s bearer GET: code=%d served=%d auth=%q", origin, rec.Code, served, gotAuth)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != origin {
				t.Errorf("%s bearer GET ACAO=%q, want %q", origin, got, origin)
			}
			if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Errorf("%s bearer GET ACAC=%q, want empty", origin, got)
			}

			// Preflight OPTIONS and bearer POST for node-placed Ad Hoc agent creation (qits-6151).
			served = 0
			preAdhoc := httptest.NewRecorder()
			req = httptest.NewRequest("OPTIONS", "/workspaces/api/adhoc/agents", nil)
			req.Header.Set("Origin", origin)
			req.Header.Set("Access-Control-Request-Method", "POST")
			req.Header.Set("Access-Control-Request-Headers", "authorization, content-type")
			h.ServeHTTP(preAdhoc, req)
			if preAdhoc.Code != http.StatusNoContent || served != 0 {
				t.Errorf("%s adhoc preflight: code=%d served=%d", origin, preAdhoc.Code, served)
			}
			if got := preAdhoc.Header().Get("Access-Control-Allow-Origin"); got != origin {
				t.Errorf("%s adhoc preflight ACAO=%q, want %q", origin, got, origin)
			}
			if got := preAdhoc.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Errorf("%s adhoc preflight ACAC=%q, want empty", origin, got)
			}

			served, gotAuth = 0, ""
			rec = httptest.NewRecorder()
			req = httptest.NewRequest("POST", "/workspaces/api/adhoc/agents", strings.NewReader(`{"projectId":"shop","home":"nodes","admin":false}`))
			req.Header.Set("Origin", origin)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || served != 1 || gotAuth != "Bearer "+token {
				t.Errorf("%s adhoc bearer POST: code=%d served=%d auth=%q", origin, rec.Code, served, gotAuth)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != origin {
				t.Errorf("%s adhoc bearer POST ACAO=%q, want %q", origin, got, origin)
			}
			if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Errorf("%s adhoc bearer POST ACAC=%q, want empty", origin, got)
			}

			// WebSocket qits.bearer upgrade passes the gate on terminal and audio routes.
			for _, wsPath := range wsPaths {
				served, gotAuth = 0, ""
				rec = httptest.NewRecorder()
				h.ServeHTTP(rec, newWSReq(wsPath, origin))
				if rec.Code != http.StatusOK || served != 1 || gotAuth != "Bearer "+token {
					t.Errorf("%s WS %s: code=%d served=%d auth=%q", origin, wsPath, rec.Code, served, gotAuth)
				}
			}
		}
	})

	t.Run("platform and loopback origins keep existing behavior", func(t *testing.T) {
		for _, tc := range []struct {
			origin string
			creds  string
		}{
			{"https://qits." + domain, "true"},
			{"https://projects.qits." + domain, "true"},
			{"http://localhost:4200", ""},
			{"http://127.0.0.1:4200", ""},
		} {
			// Preflight OPTIONS.
			served = 0
			pre := httptest.NewRecorder()
			req := httptest.NewRequest("OPTIONS", "/workspaces/api/agents?state=ACTIVE", nil)
			req.Header.Set("Origin", tc.origin)
			req.Header.Set("Access-Control-Request-Method", "GET")
			req.Header.Set("Access-Control-Request-Headers", "authorization")
			h.ServeHTTP(pre, req)
			if pre.Code != http.StatusNoContent || served != 0 {
				t.Errorf("%s preflight: code=%d served=%d", tc.origin, pre.Code, served)
			}
			if got := pre.Header().Get("Access-Control-Allow-Origin"); got != tc.origin {
				t.Errorf("%s preflight ACAO=%q, want %q", tc.origin, got, tc.origin)
			}
			if got := pre.Header().Get("Access-Control-Allow-Credentials"); got != tc.creds {
				t.Errorf("%s preflight ACAC=%q, want %q", tc.origin, got, tc.creds)
			}

			// Bearer GET.
			served, gotAuth = 0, ""
			rec := httptest.NewRecorder()
			req = httptest.NewRequest("GET", "/workspaces/api/agents?state=ACTIVE", nil)
			req.Header.Set("Origin", tc.origin)
			req.Header.Set("Authorization", "Bearer "+token)
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || served != 1 {
				t.Errorf("%s bearer GET: code=%d served=%d", tc.origin, rec.Code, served)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != tc.origin {
				t.Errorf("%s bearer GET ACAO=%q, want %q", tc.origin, got, tc.origin)
			}
			if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != tc.creds {
				t.Errorf("%s bearer GET ACAC=%q, want %q", tc.origin, got, tc.creds)
			}

			// WebSocket qits.bearer upgrade.
			for _, wsPath := range wsPaths {
				served, gotAuth = 0, ""
				rec = httptest.NewRecorder()
				h.ServeHTTP(rec, newWSReq(wsPath, tc.origin))
				if rec.Code != http.StatusOK || served != 1 || gotAuth != "Bearer "+token {
					t.Errorf("%s WS %s: code=%d served=%d", tc.origin, wsPath, rec.Code, served)
				}
			}
		}
	})

	t.Run("blocked origins get no CORS headers and 403 on WebSocket bearer upgrades", func(t *testing.T) {
		blocked := []string{
			"https://public." + domain,
			"https://x.public." + domain,
			"https://app.public." + domain,
			"https://public.qits." + domain,
			"https://x.nodes." + domain,
			"https://nodes." + domain,
			"https://node." + domain,
			"https://a.b.qits." + domain,
			"https://a.b.c." + domain,
			"https://" + domain,
			"null",
			"https://shop." + domain + ":8443",
			"https://app.shop." + domain + ":8443",
			"http://shop." + domain,
			"http://app.shop." + domain,
			"https://evil.example",
		}
		for _, origin := range blocked {
			// Preflight OPTIONS is not answered 204 and emits no ACAO/ACAC.
			served = 0
			pre := httptest.NewRecorder()
			req := httptest.NewRequest("OPTIONS", "/workspaces/api/agents?state=ACTIVE", nil)
			req.Header.Set("Origin", origin)
			req.Header.Set("Access-Control-Request-Method", "GET")
			req.Header.Set("Access-Control-Request-Headers", "authorization")
			h.ServeHTTP(pre, req)
			if pre.Code == http.StatusNoContent || served != 0 {
				t.Errorf("%s preflight unexpectedly admitted: code=%d served=%d", origin, pre.Code, served)
			}
			if got := pre.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("%s preflight ACAO=%q, want empty", origin, got)
			}
			if got := pre.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Errorf("%s preflight ACAC=%q, want empty", origin, got)
			}

			// Bearer GET gets no CORS headers.
			served = 0
			rec := httptest.NewRecorder()
			req = httptest.NewRequest("GET", "/workspaces/api/agents?state=ACTIVE", nil)
			req.Header.Set("Origin", origin)
			req.Header.Set("Authorization", "Bearer "+token)
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || served != 1 {
				t.Errorf("%s bearer GET: code=%d served=%d", origin, rec.Code, served)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("%s bearer GET ACAO=%q, want empty", origin, got)
			}
			if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Errorf("%s bearer GET ACAC=%q, want empty", origin, got)
			}

			// WebSocket qits.bearer upgrade gets 403 Forbidden.
			for _, wsPath := range wsPaths {
				served = 0
				rec = httptest.NewRecorder()
				h.ServeHTTP(rec, newWSReq(wsPath, origin))
				if rec.Code != http.StatusForbidden || served != 0 {
					t.Errorf("%s WS %s: code=%d served=%d, want 403 and served=0", origin, wsPath, rec.Code, served)
				}
			}
		}
	})
}
