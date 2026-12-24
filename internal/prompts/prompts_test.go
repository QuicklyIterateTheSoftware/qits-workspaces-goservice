package prompts_test

import (
	"encoding/base64"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/prompts"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

func service(t *testing.T) (*prompts.Service, uuid.UUID) {
	t.Helper()
	db := testkit.Database(t)
	id := uuid.New()
	w, b := "w", "ticket/w"
	if _, err := store.New(db).InsertAgent(t.Context(), store.InsertAgentParams{ID: id, RepositoryID: "repo-1", WorkID: &w,
		WrapperBranch: &b, Harness: apigen.AgentHarnessClaude.String(), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return &prompts.Service{DB: db, DraftMaxBytes: 64, AttachmentMaxBytes: 1 << 10}, id
}

func status(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return http.StatusOK
	}
	r, ok := prompts.AsRefusal(err)
	if !ok {
		t.Fatalf("not a refusal: %v", err)
	}
	return r.Status
}

// A draft the taskPrompt tool would serve: a non-blank serialized prompt, or an image.
func TestHasDeliverablePrompt(t *testing.T) {
	s, id := service(t)
	ctx := t.Context()
	if ok, err := s.HasDeliverablePrompt(ctx, id); ok || err != nil {
		t.Fatalf("no draft: %v %v", ok, err)
	}
	blank := "  "
	if _, err := s.SaveDraft(ctx, id, `{}`, &blank); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.HasDeliverablePrompt(ctx, id); ok {
		t.Fatal("a blank prompt is deliverable")
	}
	if _, err := s.AddAttachment(ctx, id, prompts.Image{Label: "x", Source: "PASTE", Data: png}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.HasDeliverablePrompt(ctx, id); !ok {
		t.Fatal("an image is not deliverable")
	}
	if err := s.DeleteDraft(ctx, id); err != nil {
		t.Fatal(err)
	}
	prompt := "go"
	if _, err := s.SaveDraft(ctx, id, `{}`, &prompt); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.HasDeliverablePrompt(ctx, id); !ok {
		t.Fatal("a prompt is not deliverable")
	}
	if _, err := s.HasDeliverablePrompt(ctx, uuid.New()); status(t, err) != http.StatusNotFound {
		t.Fatalf("an unknown agent: %v", err)
	}
}

// A run records the version it delivered.
func TestRecordRun(t *testing.T) {
	s, id := service(t)
	ctx := t.Context()
	if err := s.RecordRun(ctx, id, "cmd-0"); err != nil {
		t.Fatalf("no draft: %v", err)
	}
	if _, err := s.SaveDraft(ctx, id, `{"v":1}`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveDraft(ctx, id, `{"v":2}`, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordRun(ctx, id, "cmd-1"); err != nil {
		t.Fatal(err)
	}
	d, err := s.GetDraft(ctx, id)
	if err != nil || d.LastRunAt == nil || d.LastRunPromptVersion == nil || *d.LastRunPromptVersion != d.PromptVersion ||
		*d.LastRunCommandID != "cmd-1" {
		t.Fatalf("%+v %v", d, err)
	}
}

// The limits: the draft's two strings together, and one image's decoded bytes.
func TestLimits(t *testing.T) {
	s, id := service(t)
	ctx := t.Context()
	prompt := string(make([]byte, 60))
	if _, err := s.SaveDraft(ctx, id, `"1234"`, &prompt); status(t, err) != http.StatusRequestEntityTooLarge {
		t.Fatalf("over the draft limit: %v", err)
	}
	if _, err := s.SaveDraft(ctx, id, `"1"`, nil); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 1<<10+1)
	copy(big, []byte{0xFF, 0xD8, 0xFF})
	if _, err := s.AddAttachment(ctx, id, prompts.Image{Label: "x", Source: "SKETCH", Data: base64.StdEncoding.EncodeToString(big)}); status(t, err) != http.StatusRequestEntityTooLarge {
		t.Fatalf("over the image limit: %v", err)
	}
	if got := (&prompts.Service{}).DraftMax(); got != prompts.DefaultDraftMaxBytes {
		t.Fatalf("the default: %d", got)
	}
}

func TestSniff(t *testing.T) {
	for in, want := range map[string]string{
		"\x89PNG\r\n\x1a\nrest": "image/png", "\xFF\xD8\xFFrest": "image/jpeg", "GIF89a": "", "": "", "\x89PNG": "",
	} {
		if got := prompts.Sniff([]byte(in)); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

// Deleting for an agent takes the draft and every image, and nothing of another agent.
func TestDeleteForAgent(t *testing.T) {
	s, id := service(t)
	ctx := t.Context()
	if _, err := s.SaveDraft(ctx, id, `{}`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddAttachment(ctx, id, prompts.Image{Label: "x", Source: "PASTE", Data: png}); err != nil {
		t.Fatal(err)
	}
	if err := prompts.DeleteForAgent(ctx, store.New(s.DB), id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetDraft(ctx, id); status(t, err) != http.StatusNotFound {
		t.Fatalf("the draft: %v", err)
	}
	if ids, err := s.AttachmentIDs(ctx, id); err != nil || len(ids) != 0 {
		t.Fatalf("%v %v", ids, err)
	}
}
