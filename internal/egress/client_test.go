package egress

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientGetAndPutCredentials(t *testing.T) {
	var gotMethod, gotPath, gotQuery, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/egress/api/claude-credential":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"held":true,"usable":true,"expiresAt":"2026-12-31T10:00:00Z","refreshExpiresAt":"2027-01-10T10:00:00Z","source":"workspaces-sign-in","updatedAt":"2026-12-30T10:00:00Z","lastRefreshAt":null,"lastRefreshError":null}`))
		case r.Method == http.MethodGet && r.URL.Path == "/egress/api/agy-credential":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"held":true,"usable":true,"expiresAt":"2026-12-31T10:00:00Z","idTokenEmail":"ops@example.test","source":"workspaces-sign-in","updatedAt":"2026-12-30T10:00:00Z","lastRefreshAt":null,"lastRefreshError":null}`))
		case r.Method == http.MethodPut && r.URL.RawQuery == "mode=replace":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	ctx := context.Background()

	cs, err := c.ClaudeCredential(ctx)
	if err != nil || !cs.Held || !cs.Usable || cs.RefreshExpiresAt == nil {
		t.Fatalf("ClaudeCredential: %+v %v", cs, err)
	}
	as, err := c.AgyCredential(ctx)
	if err != nil || !as.Held || !as.Usable || as.IDTokenEmail == nil || *as.IDTokenEmail != "ops@example.test" {
		t.Fatalf("AgyCredential: %+v %v", as, err)
	}

	marker := "MARKER_SECRET_VALUE_12345"
	if err := c.PutClaudeCredential(ctx, json.RawMessage(`{"accessToken":"`+marker+`","refreshToken":"r"}`)); err != nil {
		t.Fatalf("PutClaudeCredential: %v", err)
	}
	if gotMethod != http.MethodPut || gotPath != "/egress/api/claude-credential" || gotQuery != "mode=replace" || !strings.Contains(gotBody, marker) {
		t.Fatalf("unexpected put: %s %s?%s", gotMethod, gotPath, gotQuery)
	}

	if err := c.PutAgyCredential(ctx, json.RawMessage(`{"accessToken":"`+marker+`","refreshToken":"r"}`)); err != nil {
		t.Fatalf("PutAgyCredential: %v", err)
	}
	if gotPath != "/egress/api/agy-credential" || gotQuery != "mode=replace" {
		t.Fatalf("unexpected agy put: %s?%s", gotPath, gotQuery)
	}
}

func TestPutCredentialErrorNeverLeaksSecret(t *testing.T) {
	marker := "SUPER_SECRET_MARKER_XYZ"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"error":"bad token ` + marker + `"}`))
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	err := c.PutClaudeCredential(context.Background(), json.RawMessage(`{"accessToken":"`+marker+`","refreshToken":"r"}`))
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), marker) {
		t.Fatalf("error leaked secret: %v", err)
	}
}

func TestClientClaudeQuota(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/egress/api/claude-quota" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		queries = append(queries, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"limits":[{"window":"WEEKLY","usedPercent":98,"resetsAt":"2027-01-03T20:00:00Z","observedAt":"2026-12-30T16:20:00Z"}],"rateLimitedUntil":null,"refreshError":null}`))
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	snap, err := c.ClaudeQuota(context.Background(), false)
	if err != nil || len(snap.Limits) != 1 || snap.Limits[0].UsedPercent != 98 {
		t.Fatalf("ClaudeQuota(false): %+v %v", snap, err)
	}
	if _, err := c.ClaudeQuota(context.Background(), true); err != nil {
		t.Fatalf("ClaudeQuota(true): %v", err)
	}
	if len(queries) != 2 || queries[0] != "" || queries[1] != "refresh=true" {
		t.Fatalf("unexpected queries: %v", queries)
	}
}
