package ingress

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/auth"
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
