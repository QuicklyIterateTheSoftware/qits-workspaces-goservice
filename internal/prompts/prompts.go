// Package prompts is an agent's prompt draft and its images (Java WorkspacePromptDraftService and
// WorkspacePromptAttachmentService): rows in this service's database, so they read and write
// while the agent's workspace is stopped. The content of a draft is opaque JSON the compose UI
// owns; the service checks only that it is one JSON document within the size limit. An image is
// checked by its bytes: only PNG and JPEG are kept, and the type stored is the sniffed one.
//
// A removed agent's draft and images stay until its row is deleted, which takes them with it
// (on delete cascade), as in Java: nothing deletes them when a workspace is resolved.
package prompts

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The default limits (qits.workspace.prompt-draft-max-bytes, prompt-attachment-max-bytes).
const (
	DefaultDraftMaxBytes      = 2 << 20
	DefaultAttachmentMaxBytes = 2 << 20
)

// The change hint topics (WorkspaceChangeHint.Topic): text autosave and images apart, so an
// autosave never makes another view download the images again.
const (
	TopicDraft       = "PROMPT_DRAFT"
	TopicAttachments = "PROMPT_ATTACHMENTS"
)

// labelMax is the column's length.
const labelMax = 255

// Refusal is an answer to the caller: its HTTP status and message.
type Refusal struct {
	Status  int
	Message string
}

func (r *Refusal) Error() string { return r.Message }

// Answer implements calls.Refused.
func (r *Refusal) Answer() (int, apigen.APIError) {
	return r.Status, apigen.APIError{Message: r.Message}
}

func refuse(status int, format string, args ...any) error {
	return &Refusal{Status: status, Message: fmt.Sprintf(format, args...)}
}

// AsRefusal is err's refusal, when it is one.
func AsRefusal(err error) (*Refusal, bool) {
	var r *Refusal
	return r, errors.As(err, &r)
}

// Service is the drafts and images of agents.
type Service struct {
	DB lifecycle.DB
	// DraftMaxBytes caps a draft's content and serialized prompt together, in UTF-8 bytes;
	// AttachmentMaxBytes one image's bytes. The defaults when zero.
	DraftMaxBytes, AttachmentMaxBytes int64
	// Hint, when set, tells open views that a draft or the images changed: the change hint the
	// workspace event stream (qits-3347) sends. workspaceRowID is nil where Java sends none.
	Hint func(repositoryID string, workspaceRowID *int64, topic string)
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

// DraftMax is the draft limit in force.
func (s *Service) DraftMax() int64 {
	if s.DraftMaxBytes > 0 {
		return s.DraftMaxBytes
	}
	return DefaultDraftMaxBytes
}

// AttachmentMax is the image limit in force.
func (s *Service) AttachmentMax() int64 {
	if s.AttachmentMaxBytes > 0 {
		return s.AttachmentMaxBytes
	}
	return DefaultAttachmentMaxBytes
}

// NotFoundAgent is the answer for an agent id that names no live agent (AgentResolver).
func NotFoundAgent(id string) error { return refuse(http.StatusNotFound, "Agent not found: %s", id) }

// live is the agent, unless it does not exist or was removed.
func live(ctx context.Context, q *store.Queries, id uuid.UUID) (store.AgentWorktree, error) {
	a, err := q.GetAgent(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && a.State == apigen.AgentStateRemoved.String()) {
		return a, NotFoundAgent(id.String())
	}
	return a, err
}

func (s *Service) q() *store.Queries { return store.New(s.DB) }

func (s *Service) tx(ctx context.Context, fn func(q *store.Queries) error) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := fn(store.New(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) hint(a store.AgentWorktree, withRow bool, topic string) {
	if s.Hint == nil {
		return
	}
	var row *int64
	if withRow {
		row = a.WorkspaceID
	}
	s.Hint(a.Repository().Key(), row, topic)
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// --- drafts --------------------------------------------------------------------------------

// GetDraft is the agent's draft; 404 when none was saved.
func (s *Service) GetDraft(ctx context.Context, id uuid.UUID) (store.AgentPromptDraft, error) {
	q := s.q()
	if _, err := live(ctx, q, id); err != nil {
		return store.AgentPromptDraft{}, err
	}
	d, err := q.GetPromptDraft(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, refuse(http.StatusNotFound, "No prompt draft for agent: %s", id)
	}
	return d, err
}

// SaveDraft saves the agent's draft and answers the row as a later read serves it. 413 over the
// limit and 400 for content that is not one JSON document, both before the database is asked.
func (s *Service) SaveDraft(ctx context.Context, id uuid.UUID, content string, serialized *string) (store.AgentPromptDraft, error) {
	size := int64(len(content))
	if serialized != nil {
		size += int64(len(*serialized))
	}
	if size > s.DraftMax() {
		return store.AgentPromptDraft{}, refuse(http.StatusRequestEntityTooLarge, "Prompt draft exceeds the %d-byte limit", s.DraftMax())
	}
	if !json.Valid([]byte(content)) {
		return store.AgentPromptDraft{}, refuse(http.StatusBadRequest, "Prompt draft content is not valid JSON")
	}
	if serialized != nil && strings.ContainsRune(*serialized, 0) {
		return store.AgentPromptDraft{}, refuse(http.StatusBadRequest, "Prompt draft holds a NUL character")
	}
	var (
		agent store.AgentWorktree
		draft store.AgentPromptDraft
	)
	err := s.tx(ctx, func(q *store.Queries) error {
		var err error
		if agent, err = live(ctx, q, id); err != nil {
			return err
		}
		draft, err = q.UpsertPromptDraft(ctx, store.UpsertPromptDraftParams{AgentID: id, Content: content, SerializedPrompt: serialized})
		return err
	})
	if err != nil {
		return draft, err
	}
	s.hint(agent, false, TopicDraft)
	return draft, nil
}

// DeleteDraft removes the draft and its images, in one transaction: the images are the draft's
// payload. 204 whether there was a draft or not.
func (s *Service) DeleteDraft(ctx context.Context, id uuid.UUID) error {
	var agent store.AgentWorktree
	err := s.tx(ctx, func(q *store.Queries) error {
		var err error
		if agent, err = live(ctx, q, id); err != nil {
			return err
		}
		return DeleteForAgent(ctx, q, id)
	})
	if err != nil {
		return err
	}
	s.hint(agent, false, TopicDraft)
	return nil
}

// DeleteForAgent removes an agent's draft and images in the caller's transaction.
func DeleteForAgent(ctx context.Context, q *store.Queries, id uuid.UUID) error {
	if err := q.DeletePromptAttachmentsOfAgent(ctx, id); err != nil {
		return err
	}
	return q.DeletePromptDraft(ctx, id)
}

// RecordRun records that the draft's current version went to an agent run, started as
// commandID: the agent launch (qits-3344) calls it after it delivered the first turn. Nothing
// for an agent with no draft.
func (s *Service) RecordRun(ctx context.Context, id uuid.UUID, commandID string) error {
	q := s.q()
	agent, err := live(ctx, q, id)
	if err != nil {
		return err
	}
	if err := q.RecordPromptDraftRun(ctx, store.RecordPromptDraftRunParams{AgentID: id, CommandID: &commandID}); err != nil {
		return err
	}
	s.hint(agent, true, TopicDraft)
	return nil
}

// HasDeliverablePrompt tells whether the agent has a draft the taskPrompt tool would serve: a
// non-blank serialized prompt or an image. The agent launch (qits-3344) pushes a first turn only
// then.
func (s *Service) HasDeliverablePrompt(ctx context.Context, id uuid.UUID) (bool, error) {
	q := s.q()
	if _, err := live(ctx, q, id); err != nil {
		return false, err
	}
	d, err := q.GetPromptDraft(ctx, id)
	switch {
	case err == nil && d.SerializedPrompt != nil && strings.TrimSpace(*d.SerializedPrompt) != "":
		return true, nil
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return false, err
	}
	return q.HasPromptAttachments(ctx, id)
}

// --- images --------------------------------------------------------------------------------

// Image is the request to attach or replace an image.
type Image struct {
	// Label is what the compose UI shows ("Pasted image 1").
	Label string
	// Source is SKETCH or PASTE, in any case.
	Source string
	// Data is the image, base64.
	Data string
}

// check reads the image: 400 for an unknown source, data that is not base64, a label too long
// or an image that is not a PNG or JPEG; 413 over the limit. Answers the bytes, their sniffed
// type and the source.
func (s *Service) check(img Image) ([]byte, string, string, error) {
	source := strings.ToUpper(img.Source)
	if source != apigen.PromptAttachmentSourceSketch.String() && source != apigen.PromptAttachmentSourcePaste.String() {
		return nil, "", "", refuse(http.StatusBadRequest, "Unknown attachment source: %s", cut(img.Source))
	}
	if utf8.RuneCountInString(img.Label) > labelMax || strings.ContainsRune(img.Label, 0) {
		return nil, "", "", refuse(http.StatusBadRequest, "Attachment label is longer than %d characters", labelMax)
	}
	b, err := decodeBase64(img.Data)
	if err != nil {
		return nil, "", "", refuse(http.StatusBadRequest, "Attachment data is not valid base64")
	}
	if int64(len(b)) > s.AttachmentMax() {
		return nil, "", "", refuse(http.StatusRequestEntityTooLarge, "Attachment exceeds the %d-byte limit", s.AttachmentMax())
	}
	mime := Sniff(b)
	if mime == "" {
		return nil, "", "", refuse(http.StatusBadRequest, "Attachment is not a PNG or JPEG image")
	}
	return b, mime, source, nil
}

// decodeBase64 decodes as Java's basic decoder does: the standard alphabet, padding optional
// but correct when present, no line breaks.
func decodeBase64(s string) ([]byte, error) {
	if strings.ContainsAny(s, "\r\n") {
		return nil, errors.New("a line break")
	}
	if len(s)%4 == 0 {
		return base64.StdEncoding.DecodeString(s)
	}
	return base64.RawStdEncoding.DecodeString(s)
}

// Sniff is the image type of b by its first bytes: image/png, image/jpeg, or "".
func Sniff(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}):
		return "image/png"
	case bytes.HasPrefix(b, []byte{0xFF, 0xD8, 0xFF}):
		return "image/jpeg"
	}
	return ""
}

// AddAttachment attaches an image to the agent's draft and answers the row.
func (s *Service) AddAttachment(ctx context.Context, id uuid.UUID, img Image) (store.AgentPromptAttachment, error) {
	b, mime, source, err := s.check(img)
	if err != nil {
		return store.AgentPromptAttachment{}, err
	}
	attachmentID, err := uuid.NewV7()
	if err != nil {
		return store.AgentPromptAttachment{}, err
	}
	q := s.q()
	agent, err := live(ctx, q, id)
	if err != nil {
		return store.AgentPromptAttachment{}, err
	}
	row, err := q.InsertPromptAttachment(ctx, store.InsertPromptAttachmentParams{ID: attachmentID.String(), AgentID: id,
		MimeType: mime, Label: img.Label, Source: source, Bytes: b, CreatedAt: s.now().UTC().Truncate(time.Microsecond)})
	if err != nil {
		return row, err
	}
	s.hint(agent, false, TopicAttachments)
	return row, nil
}

// AttachmentIDs are the agent's images, oldest first. The list answer reads each with
// Attachment, so the images are never all in memory at once.
func (s *Service) AttachmentIDs(ctx context.Context, id uuid.UUID) ([]string, error) {
	q := s.q()
	if _, err := live(ctx, q, id); err != nil {
		return nil, err
	}
	return q.ListPromptAttachmentIDs(ctx, id)
}

// Attachment is one of the agent's images; 404 when the agent has no such image.
func (s *Service) Attachment(ctx context.Context, id uuid.UUID, attachmentID string) (store.AgentPromptAttachment, error) {
	a, err := s.q().GetPromptAttachment(ctx, store.GetPromptAttachmentParams{AgentID: id, ID: attachmentID})
	if errors.Is(err, pgx.ErrNoRows) {
		return a, refuse(http.StatusNotFound, "Attachment not found: %s", cut(attachmentID))
	}
	return a, err
}

// GetAttachment is one image of a live agent.
func (s *Service) GetAttachment(ctx context.Context, id uuid.UUID, attachmentID string) (store.AgentPromptAttachment, error) {
	if _, err := live(ctx, s.q(), id); err != nil {
		return store.AgentPromptAttachment{}, err
	}
	return s.Attachment(ctx, id, attachmentID)
}

// UpdateAttachment replaces an image in place, keeping its id: documents link to it.
func (s *Service) UpdateAttachment(ctx context.Context, id uuid.UUID, attachmentID string, img Image) (store.AgentPromptAttachment, error) {
	b, mime, source, err := s.check(img)
	if err != nil {
		return store.AgentPromptAttachment{}, err
	}
	q := s.q()
	agent, err := live(ctx, q, id)
	if err != nil {
		return store.AgentPromptAttachment{}, err
	}
	row, err := q.UpdatePromptAttachment(ctx, store.UpdatePromptAttachmentParams{AgentID: id, ID: attachmentID,
		MimeType: mime, Label: img.Label, Source: source, Bytes: b})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, refuse(http.StatusNotFound, "Attachment not found: %s", cut(attachmentID))
	}
	if err != nil {
		return row, err
	}
	s.hint(agent, true, TopicAttachments)
	return row, nil
}

// DeleteAttachment removes one of the agent's images; 404 when it has no such image.
func (s *Service) DeleteAttachment(ctx context.Context, id uuid.UUID, attachmentID string) error {
	q := s.q()
	agent, err := live(ctx, q, id)
	if err != nil {
		return err
	}
	n, err := q.DeletePromptAttachment(ctx, store.DeletePromptAttachmentParams{AgentID: id, ID: attachmentID})
	if err != nil {
		return err
	}
	if n == 0 {
		return refuse(http.StatusNotFound, "Attachment not found: %s", cut(attachmentID))
	}
	s.hint(agent, true, TopicAttachments)
	return nil
}

// cut bounds caller text echoed in a message.
func cut(s string) string {
	if len(s) > 64 {
		return s[:64]
	}
	return s
}
