package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// Every save counts a new version; a run records the version it took; the run columns survive the
// next save.
func TestPromptDraftQueries(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	a := newAgent(t, q, "w1", 1)

	if _, err := q.GetPromptDraft(ctx, a.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a draft before the first save: %v", err)
	}
	must(t, "a run with no draft", q.RecordPromptDraftRun(ctx, store.RecordPromptDraftRunParams{AgentID: a.ID, CommandID: ptr("cmd")}))
	d, err := q.UpsertPromptDraft(ctx, store.UpsertPromptDraftParams{AgentID: a.ID, Content: "{}", SerializedPrompt: ptr("hi")})
	must(t, "first save", err)
	if d.PromptVersion != 1 || d.LastRunAt != nil || *d.SerializedPrompt != "hi" {
		t.Fatalf("first save: %+v", d)
	}
	must(t, "run", q.RecordPromptDraftRun(ctx, store.RecordPromptDraftRunParams{AgentID: a.ID, CommandID: ptr("cmd-1")}))
	d, err = q.UpsertPromptDraft(ctx, store.UpsertPromptDraftParams{AgentID: a.ID, Content: `{"a":1}`})
	must(t, "second save", err)
	if d.PromptVersion != 2 || d.Content != `{"a":1}` || d.SerializedPrompt != nil || d.LastRunAt == nil ||
		*d.LastRunPromptVersion != 1 || *d.LastRunCommandID != "cmd-1" {
		t.Fatalf("second save: %+v", d)
	}
	got, err := q.GetPromptDraft(ctx, a.ID)
	if err != nil || got.PromptVersion != 2 || !got.UpdatedAt.Equal(d.UpdatedAt) {
		t.Fatalf("get: %+v %v", got, err)
	}
	must(t, "delete", q.DeletePromptDraft(ctx, a.ID))
	must(t, "delete again", q.DeletePromptDraft(ctx, a.ID))
	if _, err := q.GetPromptDraft(ctx, a.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("the draft outlived its delete: %v", err)
	}
	_, err = q.UpsertPromptDraft(ctx, store.UpsertPromptDraftParams{AgentID: uuid.New(), Content: "{}"})
	refused(t, "a draft of a missing agent", err, fkViolation, "fk_agent_prompt_draft_agent")
}

// An attachment is only ever read, changed or removed through its own agent.
func TestPromptAttachmentQueries(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	a, b := newAgent(t, q, "w1", 1), newAgent(t, q, "w2", 2)
	attach := func(agent uuid.UUID, id string, minute int) store.AgentPromptAttachment {
		t.Helper()
		att, err := q.InsertPromptAttachment(ctx, store.InsertPromptAttachmentParams{ID: id, AgentID: agent,
			MimeType: "image/png", Label: id, Source: apigen.PromptAttachmentSourcePaste.String(), Bytes: []byte{1, 2, 3}, CreatedAt: at(minute)})
		must(t, "attach "+id, err)
		return att
	}
	attach(a.ID, "a2", 2)
	attach(a.ID, "a1", 1)
	attach(b.ID, "b1", 3)

	list, err := q.ListPromptAttachments(ctx, a.ID)
	if err != nil || len(list) != 2 || list[0].ID != "a1" || list[1].ID != "a2" || string(list[0].Bytes) != "\x01\x02\x03" {
		t.Fatalf("list, oldest first: %+v %v", list, err)
	}
	if ids, err := q.ListPromptAttachmentIDs(ctx, a.ID); err != nil || len(ids) != 2 || ids[0] != "a1" || ids[1] != "a2" {
		t.Fatalf("ids, oldest first: %v %v", ids, err)
	}
	if has, err := q.HasPromptAttachments(ctx, a.ID); err != nil || !has {
		t.Fatalf("a has attachments: %v %v", has, err)
	}
	if has, err := q.HasPromptAttachments(ctx, uuid.New()); err != nil || has {
		t.Fatalf("an unknown agent has attachments: %v %v", has, err)
	}
	if _, err := q.GetPromptAttachment(ctx, store.GetPromptAttachmentParams{AgentID: a.ID, ID: "b1"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("another agent's attachment: %v", err)
	}
	if _, err := q.UpdatePromptAttachment(ctx, store.UpdatePromptAttachmentParams{AgentID: a.ID, ID: "b1", MimeType: "image/jpeg", Label: "x", Source: apigen.PromptAttachmentSourceSketch.String(), Bytes: []byte{9}}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("changed another agent's attachment: %v", err)
	}
	up, err := q.UpdatePromptAttachment(ctx, store.UpdatePromptAttachmentParams{AgentID: a.ID, ID: "a1", MimeType: "image/jpeg", Label: "sketch", Source: apigen.PromptAttachmentSourceSketch.String(), Bytes: []byte{9}})
	if err != nil || up.MimeType != "image/jpeg" || up.Label != "sketch" || up.Source != apigen.PromptAttachmentSourceSketch.String() || !up.CreatedAt.Equal(at(1)) {
		t.Fatalf("update: %+v %v", up, err)
	}
	if got, err := q.GetPromptAttachment(ctx, store.GetPromptAttachmentParams{AgentID: a.ID, ID: "a1"}); err != nil || string(got.Bytes) != "\x09" {
		t.Fatalf("get: %+v %v", got, err)
	}
	if n, err := q.DeletePromptAttachment(ctx, store.DeletePromptAttachmentParams{AgentID: a.ID, ID: "b1"}); err != nil || n != 0 {
		t.Fatalf("removed another agent's attachment: %d %v", n, err)
	}
	if n, err := q.DeletePromptAttachment(ctx, store.DeletePromptAttachmentParams{AgentID: a.ID, ID: "a1"}); err != nil || n != 1 {
		t.Fatalf("delete: %d %v", n, err)
	}
	must(t, "delete all of a", q.DeletePromptAttachmentsOfAgent(ctx, a.ID))
	if list, err := q.ListPromptAttachments(ctx, a.ID); err != nil || len(list) != 0 {
		t.Fatalf("a's attachments after the delete: %v %v", list, err)
	}
	if _, err := pool.Exec(ctx, "delete from agent_worktree where id = $1", b.ID); err != nil {
		t.Fatal(err)
	}
	if list, err := q.ListPromptAttachments(ctx, b.ID); err != nil || len(list) != 0 {
		t.Fatalf("the attachments outlived their agent: %v %v", list, err)
	}
	_, err = q.InsertPromptAttachment(ctx, store.InsertPromptAttachmentParams{ID: "x", AgentID: b.ID,
		MimeType: "image/png", Label: "x", Source: apigen.PromptAttachmentSourcePaste.String(), Bytes: []byte{1}, CreatedAt: at(4)})
	refused(t, "an attachment of a missing agent", err, fkViolation, "fk_agent_prompt_attachment_agent")
}
