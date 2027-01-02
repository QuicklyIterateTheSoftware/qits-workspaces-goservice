package lifecycle_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/toggles"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

type bearer struct{}

func (bearer) Token(context.Context) (string, error) { return "t", nil }

// Nothing but a yes of qits-toggles accepts Antigravity's terms (qits-5626).
func TestOnlyAYesAcceptsAntigravitysTerms(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
		want   bool
	}{
		"on": {http.StatusOK, "true", true}, "off": {http.StatusOK, "false", false},
		"not declared": {http.StatusNotFound, "true", false}, "an error": {http.StatusInternalServerError, "true", false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/toggles/api/toggle/workspaces-agy-terms-accepted/boolean" {
				t.Errorf("asked %s", r.URL.Path)
			}
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		}))
		opts := lifecycle.AgyTermsOptions(bearer{})
		opts.URL, opts.AllowedHosts = srv.URL, []string{srv.URL}
		client, err := toggles.New(opts)
		if err != nil {
			t.Fatal(err)
		}
		if got := lifecycle.AgyTermsAccepted(client, slog.New(slog.DiscardHandler))(ctx); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
		srv.Close()
	}
}
