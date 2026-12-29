package refusal_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/refusal"
)

func TestRefuseAndRefuseInfoLevels(t *testing.T) {
	t.Run("Watch logs Refuse at WARN", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))
		h := refusal.Watch(log, "/test", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			refusal.Refuse(r, log, "forbidden action")
			w.WriteHeader(http.StatusForbidden)
		}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/test/x", nil))
		got := buf.String()
		if !strings.Contains(got, "level=WARN") || !strings.Contains(got, "refused: forbidden action") {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("Watch logs RefuseInfo at INFO even on 403", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))
		h := refusal.Watch(log, "/test", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			refusal.RefuseInfo(r, log, "routine block")
			w.WriteHeader(http.StatusForbidden)
		}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/test/memory-files/a.md", nil))
		got := buf.String()
		if !strings.Contains(got, "level=INFO") || !strings.Contains(got, "refused: routine block") || strings.Contains(got, "level=WARN") {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("RefuseInfo without Watch logs INFO", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))
		req := httptest.NewRequest(http.MethodGet, "/test/nonce", nil)
		refusal.RefuseInfo(req, log, "unknown nonce")
		got := buf.String()
		if !strings.Contains(got, "level=INFO") || !strings.Contains(got, "refused: unknown nonce") || strings.Contains(got, "level=WARN") {
			t.Fatalf("got %q", got)
		}
	})
}
