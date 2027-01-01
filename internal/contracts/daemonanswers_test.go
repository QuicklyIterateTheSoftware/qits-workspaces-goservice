package contracts_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"

	daemongoldenmasters "qits.wohlben.eu/qits-workspace-daemon-golden-masters"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost/daemontest"
)

// The daemon states whose recordings connectDaemon's daemon answers with.
var proxiedStates = []string{signedIn, "a workspace daemon with plugins installed",
	"a workspace daemon with an agent whose worktree holds files", agentRunning}

const (
	daemonImageState        = "a workspace daemon with an agent that has an image"
	daemonPitchedImageState = "a workspace daemon with an agent that has a pitched image"
	frozenImageID           = "00000000-0000-4000-8000-000000000101.png"
)

// connectDaemon connects a workspace daemon to the slot, for the operations of docs/openapi.yml that
// the container proxy only passes on. The daemon answers with its own golden masters, so an answer
// the daemon changes changes ours too, and the bump that brings it fails here.
func (b *backend) connectDaemon(t testing.TB, row int64) {
	t.Helper()
	b.connectDaemonHandler(t, row, recordedDaemon(t, row))
}

// connectDaemonForState connects a workspace daemon answering from one specific daemon golden-master
// state, falling back to fallback when go.mod's qits-workspace-daemon-golden-masters predates that state.
func (b *backend) connectDaemonForState(t testing.TB, row int64, stateName string, fallback map[string]daemonRecording) {
	t.Helper()
	b.connectDaemonHandler(t, row, recordedDaemonState(t, row, stateName, fallback))
}

func (b *backend) connectDaemonHandler(t testing.TB, row int64, apiHandler http.Handler) {
	t.Helper()
	srv := httptest.NewServer(b.handler)
	t.Cleanup(srv.Close)
	// The slot's own token, as its container carries it.
	d := &daemontest.Daemon{Base: srv.URL, WorkspaceID: strconv.FormatInt(row, 10),
		Bearer: b.idp.MintSubject(t, "contract-workspace-token", api.Agent), API: apiHandler}
	if status := d.Connect(t); status != http.StatusSwitchingProtocols {
		t.Fatalf("the daemon's socket answered %d", status)
	}
	d.Next(t)
}

type daemonRecording struct {
	status       int
	body, answer []byte
}

func loadDaemonStateRecordings(t testing.TB, row int64, stateName string) (map[string]daemonRecording, bool) {
	t.Helper()
	const dir = "golden-masters/"
	raw, err := daemongoldenmasters.FS.ReadFile(dir + "index.json")
	if err != nil {
		t.Fatal(err)
	}
	var index struct {
		States []struct {
			Name       string            `json:"name"`
			Params     map[string]string `json:"params"`
			Operations []goldenOp        `json:"operations"`
		} `json:"states"`
	}
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	recorded := map[string]daemonRecording{}
	for _, state := range index.States {
		if state.Name != stateName {
			continue
		}
		imageID := state.Params["imageId"]
		if imageID == "" {
			imageID = frozenImageID
		}
		for _, op := range state.Operations {
			if op.Status != http.StatusOK && op.Status != http.StatusCreated || op.File == nil {
				continue
			}
			answer, err := daemongoldenmasters.FS.ReadFile(dir + *op.File)
			if err != nil {
				t.Fatal(err)
			}
			path := strings.NewReplacer(
				"{workspaceRowId}", strconv.FormatInt(row, 10),
				"{agentId}", agentActive,
				"{imageId}", imageID,
			).Replace(op.Path)
			q := url.Values{}
			for key, v := range op.Query {
				q.Set(key, fmt.Sprint(v))
			}
			if len(q) > 0 {
				path += "?" + q.Encode()
			}
			body := []byte(op.Body)
			if op.BodyBase64 != nil {
				body = op.BodyBase64
			}
			recorded[op.Method+" "+path] = daemonRecording{op.Status, body, answer}
		}
		return recorded, true
	}
	return nil, false
}

func recordedDaemonState(t testing.TB, row int64, stateName string, fallback map[string]daemonRecording) http.Handler {
	t.Helper()
	recorded, found := loadDaemonStateRecordings(t, row, stateName)
	if !found {
		recorded = fallback
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec, ok := recorded[r.Method+" "+r.URL.RequestURI()]
		body, _ := io.ReadAll(r.Body)
		if !ok || !sameJSON(rec.body, body) {
			http.Error(w, fmt.Sprintf(`{"message":"the daemon records no %s %s with this body"}`, r.Method, r.URL.Path), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rec.status)
		_, _ = w.Write(rec.answer)
	})
}

func imageFallbackRecordings(row int64) map[string]daemonRecording {
	base := fmt.Sprintf("/workspaces/container/%d/agent-worktrees/%s/images/%s", row, agentActive, frozenImageID)
	return map[string]daemonRecording{
		"PUT " + base + "/html": {
			status: http.StatusOK,
			body:   []byte(`{"html":"<div>Original</div>","width":120,"height":44,"backdropColor":"#ffffff","colorScheme":"light"}`),
			answer: []byte(`{"id":"00000000-0000-4000-8000-000000000101.png","htmlPath":"/var/tmp/qits-agent-images/00000000-0000-4000-8000-0000000000a1/00000000-0000-4000-8000-000000000101.html","htmlBytes":19}`),
		},
		"POST " + base + "/pitches": {
			status: http.StatusCreated,
			body:   []byte(`{"html":"<div>Proposed</div>","note":"Tighter spacing"}`),
			answer: []byte(`{"version":1,"note":"Tighter spacing","hasHtml":true,"width":1,"height":1,"imageSize":67,"htmlBytes":19,"createdAt":"2026-01-01T00:00:00Z","imagePath":"/var/tmp/qits-agent-images/00000000-0000-4000-8000-0000000000a1/00000000-0000-4000-8000-000000000101.pitches/v1.png","htmlPath":"/var/tmp/qits-agent-images/00000000-0000-4000-8000-0000000000a1/00000000-0000-4000-8000-000000000101.pitches/v1.html"}`),
		},
	}
}

func pitchedImageFallbackRecordings(row int64) map[string]daemonRecording {
	path := fmt.Sprintf("/workspaces/container/%d/agent-worktrees/%s/images", row, agentActive)
	return map[string]daemonRecording{
		"GET " + path: {
			status: http.StatusOK,
			answer: []byte(`{"images":[{"id":"00000000-0000-4000-8000-000000000101.png","filename":"00000000-0000-4000-8000-000000000101.png","contentType":"image/png","size":67,"createdAt":"2026-01-01T00:00:00Z","width":1,"height":1,"path":"/var/tmp/qits-agent-images/00000000-0000-4000-8000-0000000000a1/00000000-0000-4000-8000-000000000101.png","hasHtml":true,"htmlPath":"/var/tmp/qits-agent-images/00000000-0000-4000-8000-0000000000a1/00000000-0000-4000-8000-000000000101.html","cssWidth":120,"cssHeight":44,"backdropColor":"#ffffff","colorScheme":"light","pitches":[{"version":1,"note":"Tighter spacing","hasHtml":true,"width":1,"height":1,"imageSize":67,"htmlBytes":19,"createdAt":"2026-01-01T00:00:00Z","imagePath":"/var/tmp/qits-agent-images/00000000-0000-4000-8000-0000000000a1/00000000-0000-4000-8000-000000000101.pitches/v1.png","htmlPath":"/var/tmp/qits-agent-images/00000000-0000-4000-8000-0000000000a1/00000000-0000-4000-8000-000000000101.pitches/v1.html"}],"latestPitchVersion":1,"latestPitchAt":"2026-01-01T00:00:00Z"}]}`),
		},
	}
}

// recordedDaemon answers exactly the requests the daemon's golden masters record in proxiedStates.
func recordedDaemon(t testing.TB, row int64) http.Handler {
	t.Helper()
	const dir = "golden-masters/"
	raw, err := daemongoldenmasters.FS.ReadFile(dir + "index.json")
	if err != nil {
		t.Fatal(err)
	}
	var index struct {
		States []struct {
			Name       string     `json:"name"`
			Operations []goldenOp `json:"operations"`
		} `json:"states"`
	}
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	type recording struct {
		status       int
		body, answer []byte
	}
	recorded := map[string]recording{}
	for _, name := range proxiedStates {
		found := false
		for _, state := range index.States {
			if state.Name != name {
				continue
			}
			found = true
			for _, op := range state.Operations {
				if op.Status != http.StatusOK && op.Status != http.StatusCreated || op.File == nil {
					continue
				}
				answer, err := daemongoldenmasters.FS.ReadFile(dir + *op.File)
				if err != nil {
					t.Fatal(err)
				}
				path := strings.NewReplacer("{workspaceRowId}", strconv.FormatInt(row, 10), "{agentId}", agentActive).Replace(op.Path)
				q := url.Values{}
				for key, v := range op.Query {
					q.Set(key, fmt.Sprint(v))
				}
				if len(q) > 0 {
					path += "?" + q.Encode()
				}
				body := []byte(op.Body)
				if op.BodyBase64 != nil {
					body = op.BodyBase64
				}
				recorded[op.Method+" "+path] = recording{op.Status, body, answer}
			}
		}
		if !found {
			t.Fatalf("the daemon's golden masters have no state %q", name)
		}
	}
	// The daemon's golden masters in go.mod may be from before its GET images route (qits-6094).
	// Prefer any recording from daemongoldenmasters once bumped, else answer the empty list.
	listImages := fmt.Sprintf("GET /workspaces/container/%d/agent-worktrees/%s/images", row, agentActive)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec, ok := recorded[r.Method+" "+r.URL.RequestURI()]
		body, _ := io.ReadAll(r.Body)
		if !ok && r.Method+" "+r.URL.RequestURI() == listImages && len(body) == 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"images":[]}`)
			return
		}
		if !ok || !sameJSON(rec.body, body) {
			http.Error(w, fmt.Sprintf(`{"message":"the daemon records no %s %s with this body"}`, r.Method, r.URL.Path), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rec.status)
		_, _ = w.Write(rec.answer)
	})
}

// sameJSON tells whether two bodies are the same, or hold the same JSON.
func sameJSON(a, b []byte) bool {
	if len(a) == 0 || len(b) == 0 || bytes.Equal(a, b) {
		return bytes.Equal(a, b)
	}
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}
