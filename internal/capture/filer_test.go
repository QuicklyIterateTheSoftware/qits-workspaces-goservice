package capture

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The filer sends qits-projects' createWork body for an IMPROVEMENT ticket
// and reads the ticket's ids back.
func TestTheFilerFilesAnImprovementTicket(t *testing.T) {
	var got map[string]any
	var path, method, contentType string
	projects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, method, contentType = r.URL.Path, r.Method, r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"00000000-0000-4000-8000-000000000001","qualifiedId":"qits-1","title":"x"}`)
	}))
	defer projects.Close()
	f := &WorkFiler{URL: projects.URL + "/", HTTP: projects.Client()}
	filed, err := f.File(context.Background(), "p-1", "Captured: Greeting", "# goal")
	if err != nil || filed != (Filed{QualifiedID: "qits-1"}) {
		t.Fatalf("%+v %v", filed, err)
	}
	want := map[string]any{"archetype": "TICKET", "project": "p-1", "title": "Captured: Greeting", "impetus": "# goal",
		"ticketType": "IMPROVEMENT"}
	if path != "/projects/api/work" || method != http.MethodPost || contentType != "application/json" || len(got) != len(want) {
		t.Fatalf("%s %s %s %v", method, path, contentType, got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s: %v", k, got[k])
		}
	}
}

func TestTheFilerFailsOnAnyOtherAnswer(t *testing.T) {
	for name, answer := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"a refusal":               {http.StatusForbidden, `{"message":"no"}`, "qits-projects answered 403: no"},
		"a server error":          {http.StatusBadGateway, ``, "qits-projects answered 502"},
		"a refusal in plain text": {http.StatusRequestEntityTooLarge, "too large\n", "qits-projects answered 413: too large"},
		"no id":                   {http.StatusCreated, `{"id":"00000000-0000-4000-8000-000000000001"}`, "without naming it"},
		"not JSON":                {http.StatusCreated, `<html>`, "without naming it"},
	} {
		t.Run(name, func(t *testing.T) {
			projects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(answer.status)
				_, _ = io.WriteString(w, answer.body)
			}))
			defer projects.Close()
			_, err := (&WorkFiler{URL: projects.URL}).File(context.Background(), "p", "t", "i")
			if err == nil || !strings.Contains(err.Error(), answer.want) {
				t.Fatalf("%v", err)
			}
		})
	}
	projects := httptest.NewServer(http.NotFoundHandler())
	projects.Close()
	if _, err := (&WorkFiler{URL: projects.URL}).File(context.Background(), "p", "t", "i"); err == nil ||
		!strings.Contains(err.Error(), "could not be asked") {
		t.Fatalf("a qits-projects that is not there: %v", err)
	}
}
