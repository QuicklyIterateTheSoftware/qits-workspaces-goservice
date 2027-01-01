package sessionapi_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api/apitest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/prompts"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/sessionapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/transcripthost"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// The ids and fixtures the Java tests use.
var (
	agentID      = uuid.MustParse("00000000-0000-4000-8000-0000000000a1")
	attachmentID = "00000000-0000-4000-8000-0000000000f1"
	sessionID    = "00000000-0000-4000-8000-0000000000d1"
)

const (
	entity       = "contract-00000001-9"
	onePixelPNG  = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="
	onePixelJPEG = "/9j/4AAQSkZJRgABAQEAYABgAAD/2wBDAAgGBgcGBQgHBwcJCQgKDBQNDAsLDBkSEw8UHRofHh0aHBwgJC4nICIsIxwcKDcpLDAxNDQ0Hyc5PTgyPC4zNDL/wAALCAABAAEBAREA/8QAFAABAAAAAAAAAAAAAAAAAAAACf/EABQQAQAAAAAAAAAAAAAAAAAAAAD/2gAIAQEAAD8AKp//2Q=="
	onePixelGIF  = "R0lGODlhAQABAIAAAP///wAAACH5BAEAAAAALAAAAAABAAEAAAICRAEAOw=="
)

type server struct {
	env    *lt.Env
	url    string
	idp    *testkit.Idp
	bearer string
	store  *transcripthost.Store
	hints  *hints
}

type hints struct {
	mu   sync.Mutex
	seen []string
}

func (h *hints) hint(repo string, row *int64, topic string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seen = append(h.seen, topic)
}

func (h *hints) topics() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.seen...)
}

func options(env *lt.Env, st *transcripthost.Store, h *hints) sessionapi.API {
	return sessionapi.API{DB: env.Service.DB, Transcripts: st, Repositories: env.Repos,
		ProjectSlug: func(_ context.Context, id string) (string, error) { return lt.SlugOf(id), nil },
		Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		Prompts:     &prompts.Service{DB: env.Service.DB, Hint: h.hint}}
}

func start(t *testing.T) *server {
	t.Helper()
	env := lt.New(t, "")
	idp := testkit.NewIdp(t)
	st, err := transcripthost.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &hints{}
	mux := http.NewServeMux()
	// The operations of a tag that other packages serve.
	type agentOthers struct {
		apigen.AgentControllerEndpoints
	}
	type projectOthers struct {
		apigen.ProjectAgentControllerEndpoints
	}
	type historyOthers struct {
		apigen.WorkspaceHistoryControllerEndpoints
	}
	served, gate := options(env, st, h), apitest.Gate(idp.Validator())
	apigen.RegisterAgentController(mux, struct {
		sessionapi.API
		agentOthers
	}{API: served}, gate, apitest.Failed)
	apigen.RegisterProjectAgentController(mux, struct {
		sessionapi.API
		projectOthers
	}{API: served}, gate, apitest.Failed)
	apigen.RegisterWorkspaceHistoryController(mux, struct {
		sessionapi.API
		historyOthers
	}{API: served}, gate, apitest.Failed)
	apigen.RegisterWorkspacePromptDraftController(mux, served, gate, apitest.Failed)
	apigen.RegisterWorkspacePromptAttachmentController(mux, served, gate, apitest.Failed)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &server{env: env, url: srv.URL, idp: idp, store: st, hints: h,
		bearer: idp.MintWith(t, map[string]any{"preferred_username": "alice"}, api.Admin)}
}

func (s *server) do(t *testing.T, method, path, bearer string, body []byte) (int, []byte, http.Header) {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, _ := http.NewRequest(method, s.url+path, r)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return res.StatusCode, out, res.Header
}

// as answers status and body for the admin.
func (s *server) as(t *testing.T, method, path string, body any) (int, string) {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			t.Fatal(err)
		}
	}
	code, out, _ := s.do(t, method, path, s.bearer, raw)
	return code, string(out)
}

// slot is row 1 of the fixture's repository; agent is placed on it.
func (s *server) slot(t *testing.T) store.Workspace {
	t.Helper()
	w, err := store.New(s.env.Service.DB).InsertSlot(t.Context(), store.InsertSlotParams{RepositoryID: lt.RepoID})
	if err != nil {
		t.Fatal(err)
	}
	w.WorkspaceID, w.RuntimeStatus = fmt.Sprintf("ws-%d", w.ID), apigen.WorkspaceRuntimeStatusRunning.String()
	s.env.Row(t, w)
	return w
}

func (s *server) agent(t *testing.T, id uuid.UUID) uuid.UUID {
	t.Helper()
	w := s.slot(t)
	return s.env.Agent(t, id, w.ID, entity, true)
}

func (s *server) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := s.env.Service.DB.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func draftPath(id uuid.UUID) string { return "/workspaces/api/agents/" + id.String() + "/prompt-draft" }
func imagesPath(id uuid.UUID) string {
	return "/workspaces/api/agents/" + id.String() + "/prompt-attachments"
}

func paste(label, data string) map[string]any {
	return map[string]any{"mimeType": "image/png", "label": label, "source": "PASTE", "dataBase64": data}
}

// The provider states of the golden masters this package answers (Java ProviderStates).
var states = map[string]func(t *testing.T, s *server){
	"an-agent-with-a-saved-prompt-draft": func(t *testing.T, s *server) {
		s.agent(t, agentID)
		prompt := "Check the rounding in the invoice totals."
		if _, err := store.New(s.env.Service.DB).UpsertPromptDraft(t.Context(), store.UpsertPromptDraftParams{AgentID: agentID,
			Content: `{"text":"Check the rounding in the invoice totals.","picked":[]}`, SerializedPrompt: &prompt}); err != nil {
			t.Fatal(err)
		}
	},
	"an-agent-with-no-prompt-draft": func(t *testing.T, s *server) { s.agent(t, agentID) },
	"an-agent-with-a-prompt-attachment": func(t *testing.T, s *server) {
		s.agent(t, agentID)
		b, _ := base64.StdEncoding.DecodeString(onePixelPNG)
		if _, err := store.New(s.env.Service.DB).InsertPromptAttachment(t.Context(), store.InsertPromptAttachmentParams{ID: attachmentID,
			AgentID: agentID, MimeType: "image/png", Label: "Pasted image 1", Source: apigen.PromptAttachmentSourcePaste.String(), Bytes: b, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	},
	"a-resolved-workspace-slot-with-an-archived-agent-session": func(t *testing.T, s *server) {
		w := s.slot(t)
		s.env.Agent(t, agentID, w.ID, entity, false)
		s.exec(t, `update workspace set status = $2, resolved_at = now(), runtime_status = $3 where id = $1`,
			w.ID, apigen.WorkspaceStatusAbandoned.String(), apigen.WorkspaceRuntimeStatusStopped.String())
		s.exec(t, `update agent_worktree set state = $2, run_state = $3, removed_at = now() where id = $1`,
			agentID, apigen.AgentStateRemoved.String(), apigen.AgentRunStateStopped.String())
		branch := "ticket/" + entity
		turn := func(typ, text, at string) string {
			return `{"type":"` + typ + `","gitBranch":"` + branch + `","timestamp":"` + at + `","message":{"content":"` + text + `"}}`
		}
		lines := turn("user", "Fix the rounding in the invoice totals.", "2026-01-01T00:05:00Z") + "\n" +
			turn("assistant", "Rounded each line before summing; the totals match now.", "2026-01-01T00:06:00Z") + "\n"
		if a, err := s.store.Append(agentID, sessionID, "main", 0, lines); err != nil || !a.Appended {
			t.Fatalf("%+v %v", a, err)
		}
		s.exec(t, `insert into agent_usage values ($1, 'claude-opus-5-5', 2, 10, 20, 30, 40, '2026-01-01T00:06:00Z', '2026-01-01T00:07:00Z'),
			($1, '', 1, 1, 2, 0, 0, '2026-01-01T00:07:00Z', '2026-01-01T00:07:00Z')`, agentID)
	},
}

// The built routes check roles as the table says: no bearer 401, a role the route does not name
// 403, and an admitted role reaches the handler.
func TestBuiltRoutesCheckTheirRoles(t *testing.T) {
	s := start(t)
	s.agent(t, agentID)
	stranger := s.idp.Mint(t, "qits:ci-run")
	agent := s.idp.MintWith(t, map[string]any{"project": lt.ProjectID}, api.Agent)
	built := apitest.Served(sessionapi.API{})
	n := 0
	for _, r := range built {
		n++
		path := strings.NewReplacer("{id}", agentID.String(), "{sessionId}", sessionID, "{attachmentId}", attachmentID).Replace(r.Path)
		if strings.HasPrefix(r.Path, "/workspaces/api/history/") {
			path = strings.Replace(r.Path, "{id}", "1", 1)
			path = strings.Replace(path, "{sessionId}", sessionID, 1)
		}
		if code, _, _ := s.do(t, r.Method, path, "", nil); code != http.StatusUnauthorized {
			t.Errorf("%s with no bearer: %d", r.Key(), code)
		}
		if code, _, _ := s.do(t, r.Method, path, stranger, nil); code != http.StatusForbidden {
			t.Errorf("%s as a stranger: %d", r.Key(), code)
		}
		code, body, _ := s.do(t, r.Method, path, agent, nil)
		admitted := false
		for _, role := range r.Roles {
			admitted = admitted || role == api.Agent
		}
		if admitted == (code == http.StatusForbidden) || code == http.StatusNotImplemented {
			t.Errorf("%s as an agent (admitted %v): %d %s", r.Key(), admitted, code, body)
		}
	}
	if n != 14 {
		t.Fatalf("%d built routes, want 14", n)
	}
}

// A delivery desk writes a draft or an image only of an agent of its own project; it reads any.
func TestTheDeskIsBoundToItsProject(t *testing.T) {
	s := start(t)
	s.agent(t, agentID)
	other := s.idp.MintWith(t, map[string]any{"project": uuid.NewString()}, api.Desk)
	own := s.idp.MintWith(t, map[string]any{"project": lt.ProjectID}, api.Desk)
	body, _ := json.Marshal(map[string]any{"content": `{"a":1}`})
	image, _ := json.Marshal(paste("Pasted image 1", onePixelPNG))
	for _, w := range []struct {
		method, path string
		body         []byte
	}{
		{http.MethodPut, draftPath(agentID), body}, {http.MethodDelete, draftPath(agentID), nil},
		{http.MethodPost, imagesPath(agentID), image}, {http.MethodPut, imagesPath(agentID) + "/" + attachmentID, image},
		{http.MethodDelete, imagesPath(agentID) + "/" + attachmentID, nil},
	} {
		code, out, _ := s.do(t, w.method, w.path, other, w.body)
		if code != http.StatusForbidden || !strings.Contains(string(out), "The delivery desk may act only within its own project.") {
			t.Errorf("%s %s by another project's desk: %d %s", w.method, w.path, code, out)
		}
	}
	if code, out, _ := s.do(t, http.MethodPut, draftPath(agentID), own, body); code != http.StatusOK {
		t.Fatalf("its own project's desk: %d %s", code, out)
	}
	if code, out, _ := s.do(t, http.MethodPost, imagesPath(agentID), own, image); code != http.StatusCreated {
		t.Fatalf("its own project's desk: %d %s", code, out)
	}
	desk := s.idp.MintWith(t, map[string]any{"project": uuid.NewString()}, api.DeskAdmin)
	if code, out, _ := s.do(t, http.MethodGet, draftPath(agentID), desk, nil); code != http.StatusOK {
		t.Fatalf("another project's desk reads: %d %s", code, out)
	}
	if code, _, _ := s.do(t, http.MethodPut, draftPath(uuid.New()), other, body); code != http.StatusNotFound {
		t.Fatalf("an unknown agent: %d", code)
	}
	s.env.Repos.Down = true
	if code, _, _ := s.do(t, http.MethodPut, draftPath(agentID), own, body); code != http.StatusForbidden {
		t.Fatalf("a project that cannot be read: %d", code)
	}
}

// --- drafts (WorkspacePromptDraftControllerTest) ---------------------------------------------

func TestAnUnsavedDraftIs404AndASavedOneComesBackWithItsVersion(t *testing.T) {
	s := start(t)
	id := s.agent(t, uuid.New())
	if code, _ := s.as(t, http.MethodGet, draftPath(id), nil); code != http.StatusNotFound {
		t.Fatalf("no draft: %d", code)
	}
	code, out := s.as(t, http.MethodPut, draftPath(id), map[string]any{
		"content": `{"blocks":[{"text":"add a health check"}]}`, "serializedPrompt": "add a health check"})
	var d struct {
		Draft map[string]any `json:"draft"`
	}
	_ = json.Unmarshal([]byte(out), &d)
	if code != http.StatusOK || d.Draft["serializedPrompt"] != "add a health check" || d.Draft["promptVersion"] != 1.0 ||
		d.Draft["updatedAt"] == nil || d.Draft["lastRunAt"] != nil || d.Draft["lastRunPromptVersion"] != nil {
		t.Fatalf("%d %s", code, out)
	}
	if !strings.Contains(out, `"lastRunAt":null`) {
		t.Fatalf("an absent field: %s", out)
	}
	code, out = s.as(t, http.MethodGet, draftPath(id), nil)
	if code != http.StatusOK || !strings.Contains(out, `"content":"{\"blocks\":[{\"text\":\"add a health check\"}]}"`) {
		t.Fatalf("%d %s", code, out)
	}
	if got := s.hints.topics(); len(got) != 1 || got[0] != prompts.TopicDraft {
		t.Fatalf("hints %v", got)
	}
}

func TestTheReturnedUpdatedAtIsTheOneALaterReadServes(t *testing.T) {
	s := start(t)
	id := s.agent(t, uuid.New())
	_, written := s.as(t, http.MethodPut, draftPath(id), map[string]any{"content": `{"a":1}`})
	_, read := s.as(t, http.MethodGet, draftPath(id), nil)
	at := regexp.MustCompile(`"updatedAt":"[^"]+"`)
	if w, r := at.FindString(written), at.FindString(read); w == "" || w != r {
		t.Fatalf("%s != %s", w, r)
	}
}

func TestMalformedContentIs400AndNothingIsWritten(t *testing.T) {
	s := start(t)
	id := s.agent(t, uuid.New())
	for _, bad := range []string{"", "   ", "{", `{"a":1} trailing`, "not json at all"} {
		code, out := s.as(t, http.MethodPut, draftPath(id), map[string]any{"content": bad})
		if code != http.StatusBadRequest || out != `{"message":"Prompt draft content is not valid JSON"}`+"\n" && out != `{"message":"Prompt draft content is not valid JSON"}` {
			t.Errorf("%q: %d %s", bad, code, out)
		}
	}
	for _, bad := range []string{`{}`, `{"content":null}`, `null`, `[`, ``} {
		if code, out, _ := s.do(t, http.MethodPut, draftPath(id), s.bearer, []byte(bad)); code != http.StatusBadRequest {
			t.Errorf("body %q: %d %s", bad, code, out)
		}
	}
	if code, _ := s.as(t, http.MethodGet, draftPath(id), nil); code != http.StatusNotFound {
		t.Fatalf("a refused save wrote: %d", code)
	}
}

func TestAnOversizedDraftIs413(t *testing.T) {
	s := start(t)
	id := s.agent(t, uuid.New())
	huge := `"` + strings.Repeat("x", 2<<20) + `"`
	if code, _ := s.as(t, http.MethodPut, draftPath(id), map[string]any{"content": huge, "serializedPrompt": "and some markdown"}); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("%d", code)
	}
	// A body past the wire limit is refused before it is read whole.
	if code, _, _ := s.do(t, http.MethodPut, draftPath(id), s.bearer, bytes.Repeat([]byte(" "), 13<<20)); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("a huge body: %d", code)
	}
	if code, _ := s.as(t, http.MethodGet, draftPath(id), nil); code != http.StatusNotFound {
		t.Fatalf("an oversized save wrote: %d", code)
	}
}

func TestDeleteIsIdempotentAndTakesTheAttachmentsWithIt(t *testing.T) {
	s := start(t)
	id := s.agent(t, uuid.New())
	if code, out := s.as(t, http.MethodPut, draftPath(id), map[string]any{"content": `{"a":1}`, "serializedPrompt": "go"}); code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	if code, out := s.as(t, http.MethodPost, imagesPath(id), paste("Pasted image 1", onePixelPNG)); code != http.StatusCreated {
		t.Fatalf("%d %s", code, out)
	}
	if code, _ := s.as(t, http.MethodDelete, draftPath(id), nil); code != http.StatusNoContent {
		t.Fatalf("%d", code)
	}
	if code, out := s.as(t, http.MethodGet, imagesPath(id), nil); code != http.StatusOK || out != `{"attachments":[]}` {
		t.Fatalf("%d %s", code, out)
	}
	if code, _ := s.as(t, http.MethodDelete, draftPath(id), nil); code != http.StatusNoContent {
		t.Fatalf("again: %d", code)
	}
	if code, _ := s.as(t, http.MethodGet, draftPath(id), nil); code != http.StatusNotFound {
		t.Fatalf("%d", code)
	}
}

func TestAnUnknownOrRemovedAgentIs404OnEveryVerb(t *testing.T) {
	s := start(t)
	removed := s.agent(t, uuid.New())
	s.exec(t, `update agent_worktree set state = $2 where id = $1`, removed, apigen.AgentStateRemoved.String())
	for _, id := range []string{"00000000-0000-4000-8000-00000000dead", removed.String()} {
		for _, r := range []struct {
			method, path string
			body         any
		}{
			{http.MethodGet, "/prompt-draft", nil}, {http.MethodPut, "/prompt-draft", map[string]any{"content": "{}"}},
			{http.MethodDelete, "/prompt-draft", nil}, {http.MethodGet, "/prompt-attachments", nil},
			{http.MethodPost, "/prompt-attachments", paste("Pasted image 1", onePixelPNG)},
			{http.MethodDelete, "/prompt-attachments/whatever", nil},
		} {
			code, out := s.as(t, r.method, "/workspaces/api/agents/"+id+r.path, r.body)
			if code != http.StatusNotFound || !strings.Contains(out, "Agent not found: "+id) {
				t.Errorf("%s %s of %s: %d %s", r.method, r.path, id, code, out)
			}
		}
	}
	if code, out := s.as(t, http.MethodGet, "/workspaces/api/agents/nope/prompt-draft", nil); code != http.StatusNotFound ||
		!strings.Contains(out, "Agent not found: nope") {
		t.Fatalf("a bad id: %d %s", code, out)
	}
}

// Concurrent first saves all upsert; none collides on the shared key.
func TestConcurrentFirstSavesAllSucceed(t *testing.T) {
	s := start(t)
	id := s.agent(t, uuid.New())
	const writers = 8
	codes := make(chan int, writers)
	var start sync.WaitGroup
	start.Add(1)
	for i := range writers {
		go func() {
			start.Wait()
			body, _ := json.Marshal(map[string]any{"content": fmt.Sprintf(`{"writer":%d}`, i), "serializedPrompt": fmt.Sprintf("writer %d", i)})
			req, _ := http.NewRequest(http.MethodPut, s.url+draftPath(id), bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+s.bearer)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				codes <- 0
				return
			}
			res.Body.Close()
			codes <- res.StatusCode
		}()
	}
	start.Done()
	for range writers {
		if c := <-codes; c != http.StatusOK {
			t.Fatalf("a concurrent first save answered %d", c)
		}
	}
	_, out := s.as(t, http.MethodGet, draftPath(id), nil)
	if !strings.Contains(out, `"promptVersion":`) {
		t.Fatal(out)
	}
}

// --- images (WorkspacePromptAttachmentControllerTest) ----------------------------------------

type imageList struct {
	Attachments []struct {
		ID, MimeType, Label, Source, DataBase64 string
	} `json:"attachments"`
}

func list(t *testing.T, s *server, id uuid.UUID) imageList {
	t.Helper()
	code, out := s.as(t, http.MethodGet, imagesPath(id), nil)
	var l imageList
	if code != http.StatusOK || json.Unmarshal([]byte(out), &l) != nil {
		t.Fatalf("%d %s", code, out)
	}
	return l
}

func TestAnAttachedImageComesBackWithItsBytesOldestFirst(t *testing.T) {
	s := start(t)
	id := s.agent(t, uuid.New())
	if l := list(t, s, id); l.Attachments == nil || len(l.Attachments) != 0 {
		t.Fatalf("%+v", l)
	}
	code, out := s.as(t, http.MethodPost, imagesPath(id), paste("Pasted image 1", onePixelPNG))
	var first map[string]any
	_ = json.Unmarshal([]byte(out), &first)
	if code != http.StatusCreated || first["id"] == nil || first["mimeType"] != "image/png" || first["label"] != "Pasted image 1" ||
		first["source"] != "PASTE" || first["createdAt"] == nil || first["dataBase64"] != nil {
		t.Fatalf("%d %s", code, out)
	}
	// The bytes decide, not the claim: posted as image/png, this is a JPEG.
	code, out = s.as(t, http.MethodPost, imagesPath(id), map[string]any{"mimeType": "image/png", "label": "Sketch 1", "source": "sketch", "dataBase64": onePixelJPEG})
	if code != http.StatusCreated || !strings.Contains(out, `"mimeType":"image/jpeg"`) || !strings.Contains(out, `"source":"SKETCH"`) {
		t.Fatalf("%d %s", code, out)
	}
	l := list(t, s, id)
	if len(l.Attachments) != 2 || l.Attachments[0].ID != first["id"] || l.Attachments[0].DataBase64 != onePixelPNG ||
		l.Attachments[1].Label != "Sketch 1" {
		t.Fatalf("%+v", l)
	}
	if got := s.hints.topics(); len(got) != 2 || got[0] != prompts.TopicAttachments {
		t.Fatalf("hints %v", got)
	}
}

func TestContentHasAStableBrowserURLWhenTheSketchIsUpdated(t *testing.T) {
	s := start(t)
	id := s.agent(t, uuid.New())
	_, out := s.as(t, http.MethodPost, imagesPath(id), paste("Sketch 1", onePixelPNG))
	var added map[string]any
	_ = json.Unmarshal([]byte(out), &added)
	aid := added["id"].(string)
	if v, err := uuid.Parse(aid); err != nil || v.Version() != 7 {
		t.Fatalf("the id %q", aid)
	}
	content := imagesPath(id) + "/" + aid + "/content"
	code, got, h := s.do(t, http.MethodGet, content, s.bearer, nil)
	png, _ := base64.StdEncoding.DecodeString(onePixelPNG)
	if code != http.StatusOK || h.Get("Content-Type") != "image/png" || h.Get("Cache-Control") != "no-cache" ||
		h.Get("X-Content-Type-Options") != "nosniff" || !bytes.Equal(got, png) {
		t.Fatalf("%d %v", code, h)
	}
	code, out = s.as(t, http.MethodPut, imagesPath(id)+"/"+aid, map[string]any{"mimeType": "image/png", "label": "Sketch 1", "source": "SKETCH", "dataBase64": onePixelJPEG})
	if code != http.StatusOK || !strings.Contains(out, `"id":"`+aid+`"`) || !strings.Contains(out, `"mimeType":"image/jpeg"`) ||
		!strings.Contains(out, `"createdAt":"`+added["createdAt"].(string)+`"`) {
		t.Fatalf("%d %s", code, out)
	}
	jpeg, _ := base64.StdEncoding.DecodeString(onePixelJPEG)
	if code, got, h := s.do(t, http.MethodGet, content, s.bearer, nil); code != http.StatusOK || h.Get("Content-Type") != "image/jpeg" || !bytes.Equal(got, jpeg) {
		t.Fatalf("%d %v", code, h)
	}
	if code, out := s.as(t, http.MethodPut, imagesPath(id)+"/"+uuid.NewString(), paste("x", onePixelPNG)); code != http.StatusNotFound ||
		!strings.Contains(out, "Attachment not found") {
		t.Fatalf("an unknown image: %d %s", code, out)
	}
}

func TestAnythingThatIsNotAPNGOrJPEGIs400(t *testing.T) {
	s := start(t)
	id := s.agent(t, uuid.New())
	for _, c := range []struct {
		body any
		want string
	}{
		{paste("A gif", onePixelGIF), "Attachment is not a PNG or JPEG image"},
		{paste("Not base64", "!!!! not base64 !!!!"), "Attachment data is not valid base64"},
		{paste("Broken lines", onePixelPNG[:20]+"\n"+onePixelPNG[20:]), "Attachment data is not valid base64"},
		{map[string]any{"mimeType": "image/png", "label": "Whence", "source": "TELEPATHY", "dataBase64": onePixelPNG}, "Unknown attachment source: TELEPATHY"},
		{map[string]any{"label": " ", "source": "PASTE", "dataBase64": onePixelPNG}, "label must not be blank"},
		{map[string]any{"label": "x", "source": "PASTE"}, "dataBase64 must not be blank"},
		{paste(strings.Repeat("l", 256), onePixelPNG), "Attachment label is longer than 255 characters"},
	} {
		code, out := s.as(t, http.MethodPost, imagesPath(id), c.body)
		if code != http.StatusBadRequest || !strings.Contains(out, c.want) {
			t.Errorf("%s: %d %s", c.want, code, out)
		}
	}
	// Unpadded base64 decodes, as Java's decoder reads it.
	if code, out := s.as(t, http.MethodPost, imagesPath(id), paste("Unpadded", strings.TrimRight(onePixelPNG, "="))); code != http.StatusCreated {
		t.Fatalf("unpadded: %d %s", code, out)
	}
	if l := list(t, s, id); len(l.Attachments) != 1 {
		t.Fatalf("%+v", l)
	}
}

func TestAnOversizedImageIs413(t *testing.T) {
	s := start(t)
	id := s.agent(t, uuid.New())
	oversized := make([]byte, 3<<20)
	copy(oversized, []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A})
	if code, out := s.as(t, http.MethodPost, imagesPath(id), paste("Enormous", base64.StdEncoding.EncodeToString(oversized))); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("%d %s", code, out)
	}
	// Past the wire limit: refused before it is read whole.
	if code, _, _ := s.do(t, http.MethodPost, imagesPath(id), s.bearer, bytes.Repeat([]byte(" "), 7<<20)); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("a huge body: %d", code)
	}
	if l := list(t, s, id); len(l.Attachments) != 0 {
		t.Fatalf("%+v", l)
	}
}

func TestDeleteIsScopedToItsAgent(t *testing.T) {
	s := start(t)
	mine, theirs := s.agent(t, uuid.New()), s.agent(t, uuid.New())
	_, out := s.as(t, http.MethodPost, imagesPath(mine), paste("Pasted image 1", onePixelPNG))
	var added map[string]any
	_ = json.Unmarshal([]byte(out), &added)
	aid := added["id"].(string)
	if code, _ := s.as(t, http.MethodDelete, imagesPath(theirs)+"/"+aid, nil); code != http.StatusNotFound {
		t.Fatalf("another agent's image: %d", code)
	}
	if code, _, _ := s.do(t, http.MethodGet, imagesPath(theirs)+"/"+aid+"/content", s.bearer, nil); code != http.StatusNotFound {
		t.Fatalf("another agent's image content: %d", code)
	}
	if l := list(t, s, mine); len(l.Attachments) != 1 {
		t.Fatalf("%+v", l)
	}
	if code, _ := s.as(t, http.MethodDelete, imagesPath(mine)+"/"+aid, nil); code != http.StatusNoContent {
		t.Fatalf("%d", code)
	}
	if l := list(t, s, mine); len(l.Attachments) != 0 {
		t.Fatalf("%+v", l)
	}
	if code, _ := s.as(t, http.MethodDelete, imagesPath(mine)+"/"+aid, nil); code != http.StatusNotFound {
		t.Fatalf("again: %d", code)
	}
}

// --- sessions and transcripts (WorkspaceHistoryControllerTest, AgentController) -------------

func TestAWorkspaceWithNoSessionsAnswersAnEmptyList(t *testing.T) {
	s := start(t)
	w := s.slot(t)
	s.env.Agent(t, agentID, w.ID, entity, false)
	if code, out := s.as(t, http.MethodGet, fmt.Sprintf("/workspaces/api/history/%d/agent-sessions", w.ID), nil); code != http.StatusOK ||
		strings.TrimSpace(out) != `{"sessions":[]}` {
		t.Fatalf("%d %s", code, out)
	}
	if code, out := s.as(t, http.MethodGet, "/workspaces/api/agents/"+agentID.String()+"/sessions", nil); code != http.StatusOK ||
		strings.TrimSpace(out) != `{"sessions":[]}` {
		t.Fatalf("%d %s", code, out)
	}
	if code, out := s.as(t, http.MethodGet, fmt.Sprintf("/workspaces/api/history/%d/agent-sessions/%s/transcript", w.ID, sessionID), nil); code != http.StatusNotFound ||
		!strings.Contains(out, "Agent session not found: "+sessionID) {
		t.Fatalf("%d %s", code, out)
	}
}

func TestTheTranscriptAPIAnswersTheRawLines(t *testing.T) {
	s := start(t)
	states["a-resolved-workspace-slot-with-an-archived-agent-session"](t, s)
	// A sidechain is read on its own, below its marker; a blank line is left out.
	if _, err := s.store.Append(agentID, sessionID, "subagents/agent-a1.jsonl", 0, "\n{\"type\":\"assistant\",\"x\":\"</script>\"}\n"); err != nil {
		t.Fatal(err)
	}
	path := "/workspaces/api/history/1/agent-sessions/" + sessionID + "/transcript"
	if p := s.part(t, path); len(p.Lines) != 2 || !strings.Contains(p.Lines[0], "Fix the rounding") || p.Older != nil || p.Size == 0 {
		t.Fatalf("%+v", p)
	}
	if p := s.part(t, path+"?subagent=a1"); len(p.Lines) != 2 || p.Older != nil ||
		p.Lines[0] != `{"type":"qits_agent_meta","agentId":"a1"}` || p.Lines[1] != `{"type":"assistant","x":"</script>"}` {
		t.Fatalf("%+v", p)
	}
	code, list := s.as(t, http.MethodGet, "/workspaces/api/agents/"+agentID.String()+"/sessions", nil)
	if code != http.StatusOK || !strings.Contains(list, `"subagents":[{"agentId":"a1","agentType":null,"description":null,"messageCount":0}]`) {
		t.Fatalf("%d %s", code, list)
	}
}

// part reads a part of a transcript. Its answer is never larger than what the call may ask for and 16 KiB.
func (s *server) part(t *testing.T, path string) apigen.TranscriptPart {
	t.Helper()
	code, out := s.as(t, http.MethodGet, path, nil)
	most := 256 << 10
	if u, err := url.Parse(path); err != nil {
		t.Fatal(err)
	} else if n, err := strconv.Atoi(u.Query().Get("bytes")); err == nil {
		most = n
	}
	var p apigen.TranscriptPart
	if code != http.StatusOK || json.Unmarshal([]byte(out), &p) != nil || len(out) > most+16<<10 {
		t.Fatalf("GET %s: %d, %d bytes: %.300s", path, code, len(out), out)
	}
	return p
}

// No call gets a whole long session, and a client that does not know of parts is told that there is more.
func TestALongSessionIsReadInParts(t *testing.T) {
	s := start(t)
	w := s.slot(t)
	s.env.Agent(t, agentID, w.ID, entity, true)
	// The longest answers: a sign that is six bytes in an answer, and labels of nothing else.
	var held int64
	add := func(file string, at int64, data string) int64 {
		t.Helper()
		a, err := s.store.Append(agentID, sessionID, file, at, data)
		if err != nil || !a.Appended {
			t.Fatalf("%+v %v", a, err)
		}
		return a.Size
	}
	const n = 5000
	for i := range n {
		held = add("main", held, fmt.Sprintf(`{"type":"user","n":%d,"x":"%s"}`+"\n", i, strings.Repeat("<\x01", 1000)))
	}
	for _, path := range sessionPaths(agentID, w.ID, sessionID) {
		if !strings.HasSuffix(path, "/transcript") {
			continue
		}
		old := s.part(t, path)
		if first := old.Lines[0]; old.Older == nil || old.Size != held || !strings.Contains(first, `"type":"result"`) || !strings.Contains(first, "only the newest lines") ||
			!strings.Contains(old.Lines[len(old.Lines)-1], fmt.Sprintf(`"n":%d,`, n-1)) {
			t.Errorf("an old client: %.300s, older %v, size %d", first, old.Older, old.Size)
		}
		next := n - 1
		for query := "?bytes=3145728&limit=2000"; ; {
			p := s.part(t, path+query)
			for _, line := range slices.Backward(p.Lines) {
				if !strings.HasPrefix(line, fmt.Sprintf(`{"type":"user","n":%d,`, next)) {
					t.Fatalf("line %d is %.100q", next, line)
				}
				next--
			}
			if p.Older == nil {
				break
			}
			query = "?bytes=3145728&before=" + *p.Older
		}
		if next != -1 {
			t.Errorf("%d lines are missing", next+1)
		}
		if p := s.part(t, path+"?limit=3"); len(p.Lines) != 3 || p.Older == nil {
			t.Errorf("%d lines", len(p.Lines))
		}
		for query, want := range map[string]string{"limit=0": "from 1 to 2000", "limit=2001": "from 1 to 2000", "limit=x": "from 1 to 2000", "limit=": "from 1 to 2000",
			"bytes=16383": "from 16384 to 3145728", "bytes=3145729": "from 16384 to 3145728", "bytes=99999999999": "from 16384",
			"before=": "before is not", "before=5": "before is not", "before=x": "before is not", "before=99999999999999999999": "before is not"} {
			if code, out := s.as(t, http.MethodGet, path+"?"+query, nil); code != http.StatusBadRequest || !strings.Contains(out, want) {
				t.Errorf("%s: %d %.200s", query, code, out)
			}
		}
		if code, out := s.as(t, http.MethodGet, path+"?subagent=a1", nil); code != http.StatusNotFound || !strings.Contains(out, "no subagent a1") {
			t.Errorf("%d %s", code, out)
		}
	}
}

// The sums are read model by model, also of a removed agent; an agent with none has an empty list.
func TestAnAgentsUsageIsRead(t *testing.T) {
	s := start(t)
	states["a-resolved-workspace-slot-with-an-archived-agent-session"](t, s)
	other := s.agent(t, uuid.New())
	for id, want := range map[uuid.UUID]string{
		agentID: `{"countedSince":"2026-01-01T00:06:00Z","models":[` +
			`{"model":null,"messages":1,"inputTokens":1,"outputTokens":2,"cacheCreationTokens":0,"cacheReadTokens":0},` +
			`{"model":"claude-opus-5-5","messages":2,"inputTokens":10,"outputTokens":20,"cacheCreationTokens":30,"cacheReadTokens":40}]}`,
		other: `{"countedSince":null,"models":[]}`,
	} {
		if code, out := s.as(t, http.MethodGet, "/workspaces/api/agents/"+id.String()+"/usage", nil); code != http.StatusOK || strings.TrimSpace(out) != want {
			t.Errorf("%d %s\nwant %s", code, out, want)
		}
	}
}

func TestASessionThisWorkspaceOrAgentDoesNotOwnIsNotFound(t *testing.T) {
	s := start(t)
	states["a-resolved-workspace-slot-with-an-archived-agent-session"](t, s)
	other := s.agent(t, uuid.New())
	for _, path := range []string{
		"/workspaces/api/agents/" + other.String() + "/sessions/" + sessionID + "/transcript",
		"/workspaces/api/history/2/agent-sessions/" + sessionID + "/transcript",
		"/workspaces/api/history/1/agent-sessions/never-shipped/transcript",
		"/workspaces/api/history/1/agent-sessions/..%2F..%2Fetc/transcript",
		"/workspaces/api/agents/" + agentID.String() + "/sessions/" + strings.Repeat("a", 200) + "/transcript",
	} {
		if code, out := s.as(t, http.MethodGet, path, nil); code != http.StatusNotFound || !strings.Contains(out, "Agent session not found") {
			t.Errorf("%s: %d %s", path, code, out)
		}
	}
}

func TestAnUnknownWorkspaceOrAgentIsNotFound(t *testing.T) {
	s := start(t)
	for path, want := range map[string]string{
		"/workspaces/api/history/77/agent-sessions":                              "Workspace not found: 77",
		"/workspaces/api/history/abc/agent-sessions":                             "Workspace not found: abc",
		"/workspaces/api/history/77/agent-sessions/" + sessionID + "/transcript": "Workspace not found: 77",
		"/workspaces/api/agents/" + agentID.String() + "/sessions":               "Agent not found: " + agentID.String(),
		"/workspaces/api/agents/" + agentID.String() + "/usage":                  "Agent not found: " + agentID.String(),
		"/workspaces/api/agents/nope/sessions":                                   "Agent not found: nope",
		"/workspaces/api/agents/" + agentID.String() + "/sessions/x/transcript":  "Agent not found: " + agentID.String(),
	} {
		if code, out := s.as(t, http.MethodGet, path, nil); code != http.StatusNotFound || !strings.Contains(out, want) {
			t.Errorf("%s: %d %s", path, code, out)
		}
	}
}

// --- whose sessions a caller reads (qits-4739) -----------------------------------------------

const (
	otherRepo    = "00000000-0000-4000-8000-0000000000b2"
	otherProject = "00000000-0000-4000-8000-0000000000e2"
)

// ship puts one session with one line into the agent's archive.
func (s *server) ship(t *testing.T, id uuid.UUID, session, text string) {
	t.Helper()
	line := `{"type":"user","timestamp":"2026-01-01T00:05:00Z","message":{"content":"` + text + `"}}` + "\n"
	if a, err := s.store.Append(id, session, "main", 0, line); err != nil || !a.Appended {
		t.Fatalf("%+v %v", a, err)
	}
}

// sessionPaths are the four routes that serve the agent's session.
func sessionPaths(id uuid.UUID, row int64, session string) []string {
	agent, history := "/workspaces/api/agents/"+id.String(), fmt.Sprintf("/workspaces/api/history/%d", row)
	return []string{agent + "/sessions", agent + "/sessions/" + session + "/transcript",
		history + "/agent-sessions", history + "/agent-sessions/" + session + "/transcript"}
}

// reads asks every path as the bearer. A 200 must serve the session's marker, and a 403 must say
// why and serve nothing of it.
func (s *server) reads(t *testing.T, who, bearer string, want int, paths ...string) {
	t.Helper()
	for _, path := range paths {
		code, out, _ := s.do(t, http.MethodGet, path, bearer, nil)
		served := strings.Contains(string(out), sessionID)
		if strings.HasSuffix(path, "/transcript") {
			served = strings.Contains(string(out), "a secret line")
		}
		refused := strings.Contains(string(out), "Agent sessions may be read only within the caller's own project.")
		if code != want || (want == http.StatusOK) != served && want != http.StatusNotFound || (want == http.StatusForbidden) != refused {
			t.Errorf("%s: GET %s: %d %s, want %d", who, path, code, out, want)
		}
	}
}

func (s *server) of(t *testing.T, project, role string) string {
	t.Helper()
	return s.idp.MintWith(t, map[string]any{"project": project}, role)
}

func TestSessionsAreReadOnlyWithinTheCallersProject(t *testing.T) {
	s := start(t)
	w := s.slot(t)
	s.env.Agent(t, agentID, w.ID, entity, true)
	s.ship(t, agentID, sessionID, "a secret line")
	paths := sessionPaths(agentID, w.ID, sessionID)
	check := func(t *testing.T) {
		t.Helper()
		s.reads(t, "its project's agent", s.of(t, lt.ProjectID, api.Agent), http.StatusOK, paths...)
		s.reads(t, "another project's agent", s.of(t, otherProject, api.Agent), http.StatusForbidden, paths...)
		s.reads(t, "an agent of no project", s.idp.Mint(t, api.Agent), http.StatusForbidden, paths...)
		s.reads(t, "an agent of a blank project", s.of(t, " ", api.Agent), http.StatusForbidden, paths...)
		s.reads(t, "its project's desk-admin", s.of(t, lt.ProjectID, api.DeskAdmin), http.StatusOK, paths...)
		s.reads(t, "another project's desk-admin", s.of(t, otherProject, api.DeskAdmin), http.StatusForbidden, paths...)
		// The history names neither desk nor system: the table refuses them there.
		s.reads(t, "its project's desk", s.of(t, lt.ProjectID, api.Desk), http.StatusOK, paths[:2]...)
		s.reads(t, "another project's desk", s.of(t, otherProject, api.Desk), http.StatusForbidden, paths[:2]...)
		s.reads(t, "the platform", s.of(t, otherProject, api.System), http.StatusOK, paths[:2]...)
		for _, role := range []string{api.Admin, api.AdminAgent} {
			s.reads(t, role+" of another project", s.of(t, otherProject, role), http.StatusOK, paths...)
			s.reads(t, role+" of no project", s.idp.Mint(t, role), http.StatusOK, paths...)
		}
		s.reads(t, "an agent that is an admin too", s.idp.MintWith(t, map[string]any{"project": otherProject}, api.Agent, api.Admin),
			http.StatusOK, paths...)
	}
	check(t)

	// Removed and resolved: the same answers.
	s.exec(t, `update agent_worktree set state = $2, run_state = $3, removed_at = now() where id = $1`,
		agentID, apigen.AgentStateRemoved.String(), apigen.AgentRunStateStopped.String())
	s.exec(t, `update workspace set status = $2, resolved_at = now(), runtime_status = $3 where id = $1`,
		w.ID, apigen.WorkspaceStatusAbandoned.String(), apigen.WorkspaceRuntimeStatusStopped.String())
	check(t)

	// An unknown id is 404 whoever asks, and so is a session nobody holds.
	unknown := sessionPaths(uuid.New(), 77, sessionID)
	never := sessionPaths(agentID, w.ID, "never-shipped")
	s.reads(t, "an unknown id", s.of(t, lt.ProjectID, api.Agent), http.StatusNotFound, append(unknown, never[1], never[3])...)
	s.reads(t, "an unknown id, no project", s.idp.Mint(t, api.Agent), http.StatusNotFound, unknown...)
	s.reads(t, "a malformed id", s.of(t, lt.ProjectID, api.Agent), http.StatusNotFound,
		"/workspaces/api/agents/nope/sessions", "/workspaces/api/history/abc/agent-sessions")
	// Another project's caller is not told which sessions there are.
	s.reads(t, "a session nobody holds", s.of(t, otherProject, api.Agent), http.StatusForbidden, never[1], never[3])
}

// Conversations are readable across projects for an agent whose token names none (qits-5427),
// whatever is known of the agent's project.
func TestAnAgentWithoutAProjectReadsTheSessionsOfEvery(t *testing.T) {
	s := start(t)
	w := s.slot(t)
	s.env.Agent(t, agentID, w.ID, entity, true)
	s.ship(t, agentID, sessionID, "a secret line")
	paths := sessionPaths(agentID, w.ID, sessionID)
	as := func(kind any, project any, roles ...string) string {
		return s.idp.MintWith(t, map[string]any{"context_kind": kind, "project": project}, roles...)
	}
	kinds := []string{"workspace", "workspace-admin", "project-agent", "named-agent", "refinement", "desk-session"}
	for _, down := range []bool{false, true} {
		s.env.Repos.Down = down
		for _, kind := range kinds {
			s.reads(t, kind, as(kind, nil, api.Agent), http.StatusOK, paths...)
			s.reads(t, kind+" of a blank project", as(kind, " ", api.Agent), http.StatusOK, paths...)
			for _, project := range []any{otherProject, "*", []string{}, 0} {
				s.reads(t, fmt.Sprintf("%s of %v", kind, project), as(kind, project, api.Agent), http.StatusForbidden, paths...)
			}
		}
		for _, kind := range []any{nil, "agent-container", "node-mirror", "ci-run", "bootstrap-publish", "repo-read", "target-runner", "desk-delivery"} {
			s.reads(t, fmt.Sprint(kind), as(kind, nil, api.Agent), http.StatusForbidden, paths...)
		}
		s.reads(t, "a session with a desk role", as("desk-session", nil, api.Agent, api.DeskAdmin), http.StatusForbidden, paths...)
	}
	s.reads(t, "an unknown id", as("workspace", nil, api.Agent), http.StatusNotFound, sessionPaths(uuid.New(), 77, sessionID)...)
	two := s.idp.MintWith(t, map[string]any{"context_kind": "workspace", "agent": uuid.NewString(), "agent_id": uuid.NewString()}, api.Agent)
	s.reads(t, "one that names two agents", two, http.StatusForbidden, paths...)
	one := s.idp.MintWith(t, map[string]any{"context_kind": "workspace", "agent": agentID.String(), "agent_id": strings.ToUpper(agentID.String())}, api.Agent)
	s.reads(t, "one that names itself twice", one, http.StatusOK, paths...)
}

func TestSessionsOfAProjectThatCannotBeLookedUpAreRefused(t *testing.T) {
	s := start(t)
	w := s.slot(t)
	s.env.Agent(t, agentID, w.ID, entity, true)
	s.ship(t, agentID, sessionID, "a secret line")
	paths := sessionPaths(agentID, w.ID, sessionID)
	own, blank := s.of(t, lt.ProjectID, api.Agent), s.of(t, "", api.Agent)
	refused := func(why string) {
		t.Helper()
		s.reads(t, why, own, http.StatusForbidden, paths...)
		s.reads(t, why+", a blank claim", blank, http.StatusForbidden, paths...)
		s.reads(t, why+", the admin", s.bearer, http.StatusOK, paths...)
	}
	s.env.Repos.Down = true
	refused("the registry is down")
	s.env.Repos.Down = false
	repo := s.env.Repos.Byid[lt.RepoID]
	repo.ProjectID = ""
	s.env.Repos.Byid[lt.RepoID] = repo
	refused("the repository names no project")
	delete(s.env.Repos.Byid, lt.RepoID)
	refused("an unknown repository")
}

// A project agent's own project decides, not its repository's. On the history the workspace's
// repository decides first, and an agent of another project there is left out.
func TestAProjectAgentsOwnProjectDecides(t *testing.T) {
	s := start(t)
	q := store.New(s.env.Service.DB)
	s.env.Repos.Byid[otherRepo] = lifecycle.RepositoryWithProject{ID: otherRepo, Name: "moved", ProjectID: otherProject, MainBranch: "main"}
	w, err := q.InsertProjectSlot(t.Context(), store.InsertProjectSlotParams{RepositoryID: otherRepo})
	if err != nil {
		t.Fatal(err)
	}
	text := func(v string) *string { return &v }
	add := func(id uuid.UUID, project, name, session, line string) {
		t.Helper()
		slug := lt.SlugOf(project)
		if _, err := q.InsertProjectAgent(t.Context(), store.InsertProjectAgentParams{ID: id, RepositoryID: otherRepo,
			ProjectSlug: &slug, AgentName: &name, Surface: text("project.agent"), TokenKind: text("named-agent"),
			TokenContext: &name, Harness: apigen.AgentHarnessClaude.String(), RunState: apigen.AgentRunStateStopped.String(), CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		s.exec(t, `update agent_worktree set workspace_id = $2 where id = $1`, id, w.ID)
		s.ship(t, id, session, line)
	}
	stayed := "00000000-0000-4000-8000-0000000000d2"
	stayedID := uuid.New()
	add(agentID, otherProject, "fox", sessionID, "a secret line")
	add(stayedID, lt.ProjectID, "owl", stayed, "an older line")

	paths, old := sessionPaths(agentID, w.ID, sessionID), sessionPaths(stayedID, w.ID, stayed)
	own, before := s.of(t, otherProject, api.Agent), s.of(t, lt.ProjectID, api.Agent)
	s.reads(t, "its own project", own, http.StatusOK, paths...)
	s.reads(t, "another project", before, http.StatusForbidden, paths...)
	s.reads(t, "the repository's project", own, http.StatusForbidden, old[:2]...)
	if code, out, _ := s.do(t, http.MethodGet, old[1], before, nil); code != http.StatusOK || !strings.Contains(string(out), "an older line") {
		t.Errorf("the project its row names: %d %s", code, out)
	}
	if code, out, _ := s.do(t, http.MethodGet, old[2], own, nil); code != http.StatusOK || strings.Contains(string(out), stayed) {
		t.Errorf("the workspace's sessions hold another project's: %d %s", code, out)
	}
	s.reads(t, "another project's session in the workspace", own, http.StatusNotFound, old[3])
	if code, out := s.as(t, http.MethodGet, old[2], nil); code != http.StatusOK || !strings.Contains(out, stayed) || !strings.Contains(out, sessionID) {
		t.Errorf("the admin reads both: %d %s", code, out)
	}
	// The row's project needs no registry; the workspace's does.
	s.env.Repos.Down = true
	s.reads(t, "the registry is down", own, http.StatusOK, paths[:2]...)
	s.reads(t, "the registry is down", own, http.StatusForbidden, paths[2:]...)
	s.env.Repos.Down = false
	s.exec(t, `update agent_worktree set project_slug = ' ' where id = $1`, agentID)
	s.reads(t, "a blank project", own, http.StatusForbidden, paths...)
	s.reads(t, "a blank project, a blank claim", s.of(t, " ", api.Agent), http.StatusForbidden, paths...)
}

// A failure the caller did not cause answers 500 and says nothing of its detail.
func TestAFailureSaysNothingOfItsDetail(t *testing.T) {
	s := start(t)
	id := s.agent(t, uuid.New())
	s.exec(t, `alter table agent_prompt_draft rename to agent_prompt_draft_gone`)
	code, out := s.as(t, http.MethodGet, draftPath(id), nil)
	if code != http.StatusInternalServerError || strings.Contains(out, "agent_prompt_draft") {
		t.Fatalf("%d %s", code, out)
	}
}

// The refinement sessions of every project run in one workspace (qits-5404): each is of its item's project,
// whose token it has, and reads its own conversation there, on the history too.
func TestARefinementSessionIsOfItsItemsProject(t *testing.T) {
	s := start(t)
	q := store.New(s.env.Service.DB)
	w, err := q.InsertProjectSlot(t.Context(), store.InsertProjectSlotParams{RepositoryID: lt.RepoID})
	if err != nil {
		t.Fatal(err)
	}
	text := func(v string) *string { return &v }
	slug := lt.SlugOf(lt.ProjectID)
	add := func(id uuid.UUID, item, session string) {
		t.Helper()
		if _, err := q.InsertProjectAgent(t.Context(), store.InsertProjectAgentParams{ID: id, RepositoryID: lt.RepoID,
			ProjectSlug: &slug, AgentName: text("refinement-" + item), Surface: text("epic.chat"), TokenKind: text("refinement"),
			TokenContext: text(item), TokenEntityQualifiedID: &item, Harness: apigen.AgentHarnessClaude.String(),
			RunState: apigen.AgentRunStateStopped.String(), CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		s.exec(t, `update agent_worktree set workspace_id = $2 where id = $1`, id, w.ID)
		s.ship(t, id, session, "a secret line")
	}
	ownID, ownSession := uuid.New(), "00000000-0000-4000-8000-0000000000d2"
	add(agentID, lt.SlugOf(otherProject)+"-12", sessionID)
	add(ownID, slug+"-9", ownSession)
	room := func(project string) string {
		return s.idp.MintWith(t, map[string]any{"project": project, "context_kind": "refinement"}, api.Agent)
	}
	theirs, ours := sessionPaths(agentID, w.ID, sessionID), sessionPaths(ownID, w.ID, ownSession)
	s.reads(t, "the room of another project's item", room(otherProject), http.StatusOK, theirs...)
	s.reads(t, "the room of the workspace's project", room(lt.ProjectID), http.StatusOK, ours[1], ours[3])
	s.reads(t, "each other's", room(otherProject), http.StatusForbidden, ours[:2]...)
	s.reads(t, "each other's", room(lt.ProjectID), http.StatusForbidden, theirs[:2]...)
	s.reads(t, "each other's on the history", room(otherProject), http.StatusNotFound, ours[3])
	s.reads(t, "each other's on the history", room(lt.ProjectID), http.StatusNotFound, theirs[3])
	for project, not := range map[string]string{otherProject: ownSession, lt.ProjectID: sessionID} {
		if code, out, _ := s.do(t, http.MethodGet, ours[2], room(project), nil); code != http.StatusOK || strings.Contains(string(out), not) {
			t.Errorf("the workspace's sessions for %s: %d %s", project, code, out)
		}
	}
	s.reads(t, "a third project", room("00000000-0000-4000-8000-0000000000e3"), http.StatusForbidden, append(theirs, ours...)...)
}

// During the ui-builder <-> refiner cutover, last-answer falls back between the two names (qits-6153).
func TestProjectAgentLastAnswerFallsBackBetweenRefinerAndUiBuilder(t *testing.T) {
	s := start(t)
	q := store.New(s.env.Service.DB)
	system := s.idp.Mint(t, api.System)
	text := func(v string) *string { return &v }
	slug := lt.SlugOf(lt.ProjectID)
	lastAnswer := func(name string) (int, apigen.ProjectAgentAnswer) {
		t.Helper()
		code, body, _ := s.do(t, http.MethodGet, "/workspaces/api/projects/"+lt.ProjectID+"/agents/"+name+"/last-answer", system, nil)
		var out apigen.ProjectAgentAnswer
		if code == http.StatusOK {
			if err := json.Unmarshal(body, &out); err != nil {
				t.Fatalf("unmarshal %s: %v", body, err)
			}
		}
		return code, out
	}

	// Neither exists yet.
	for _, name := range []string{"refiner", "ui-builder", "other"} {
		if code, _ := lastAnswer(name); code != http.StatusNotFound {
			t.Fatalf("%s before insert: got %d, want 404", name, code)
		}
	}

	// Legacy ui-builder row: querying "refiner" falls back to it.
	if _, err := q.InsertProjectAgent(t.Context(), store.InsertProjectAgentParams{ID: agentID, RepositoryID: lt.RepoID,
		ProjectSlug: &slug, AgentName: text("ui-builder"), Surface: text("project.ui-builder"), TokenKind: text("named-agent"),
		TokenContext: text(lt.ProjectID), SessionID: text(sessionID), Harness: apigen.AgentHarnessClaude.String(),
		RunState: apigen.AgentRunStateStopped.String(), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ui-builder", "refiner"} {
		code, ans := lastAnswer(name)
		if code != http.StatusOK || ans.AgentID != agentID.String() || ans.SessionID == nil || *ans.SessionID != sessionID {
			t.Fatalf("with ui-builder row, GET %s: code=%d ans=%+v", name, code, ans)
		}
	}

	// Renamed to refiner: querying legacy "ui-builder" falls back to it.
	s.exec(t, `update agent_worktree set agent_name = 'refiner', surface = 'project.refiner' where id = $1`, agentID)
	for _, name := range []string{"refiner", "ui-builder"} {
		code, ans := lastAnswer(name)
		if code != http.StatusOK || ans.AgentID != agentID.String() || ans.SessionID == nil || *ans.SessionID != sessionID {
			t.Fatalf("with refiner row, GET %s: code=%d ans=%+v", name, code, ans)
		}
	}
	if code, _ := lastAnswer("other"); code != http.StatusNotFound {
		t.Fatalf("other: got %d, want 404", code)
	}
}
