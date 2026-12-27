// Package sessionapi is the HTTP side of an agent's prompt draft, its images, and the sessions
// and transcripts its daemon shipped (qits-3345): the routes of the Java
// WorkspacePromptDraftController, WorkspacePromptAttachmentController, the session routes of
// AgentController and the agent-session routes of WorkspaceHistoryController. The role checks
// are the route table's (internal/api); this package adds the desk binding and the bodies.
//
// Who may do what, beyond the roles: a delivery desk writes a draft or an image only of an agent
// of its own project, and every reader reads any agent's draft and images, as in Java. Sessions and
// transcripts are read by admin, admin-agent, system and an agent whose token names no project
// (desk.ReadsConversations, qits-5427) of every project, and by everybody else, an agent and the
// desk, only of the project their token names (qits-4739).
package sessionapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/prompts"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/transcripthost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// API is the operations of the drafts, the images and the sessions.
type API struct {
	DB lifecycle.DB
	// Prompts is the drafts and images.
	Prompts *prompts.Service
	// Transcripts is the transcript store the session routes read.
	Transcripts *transcripthost.Store
	// Repositories names an agent's project, for the desk binding and the session reads.
	Repositories lifecycle.Repositories
	// ProjectSlug is the slug of the project with a UUID, "" when there is none.
	ProjectSlug func(ctx context.Context, id string) (string, error)
	// Log is where the operations that write their own answer say what failed; the default log
	// when nil.
	Log *slog.Logger
}

// Failure is what the log calls a failed operation of this package.
const Failure = "a session or prompt request failed"

func (a API) q() *store.Queries { return store.New(a.DB) }

func (a API) reads() transcripthost.Reads {
	return transcripthost.Reads{Queries: a.q(), Store: a.Transcripts}
}

func (a API) log() *slog.Logger {
	if a.Log != nil {
		return a.Log
	}
	return slog.Default()
}

// fail answers an operation that writes its own answer.
func (a API) fail(w http.ResponseWriter, r *http.Request, err error) {
	calls.Fail(w, r, calls.Failed(a.log(), Failure), err)
}

// agentID reads the {id} path parameter: a UUID, else 404 as Java's AgentController.agentId.
func agentID(raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil || len(raw) != 36 {
		return uuid.Nil, notFound("Agent not found: " + cut(raw))
	}
	return id, nil
}

func notFound(message string) error { return calls.Refuse(http.StatusNotFound, message) }

func badRequest(message string) error { return calls.Refuse(http.StatusBadRequest, message) }

// known is err, as the 404 it stands for: a missing agent, workspace or session.
func known(err error, id, session string) error {
	switch {
	case errors.Is(err, transcripthost.ErrNoAgent):
		return notFound("Agent not found: " + id)
	case errors.Is(err, transcripthost.ErrNoWorkspace):
		return notFound("Workspace not found: " + id)
	case errors.Is(err, transcripthost.ErrNoSession):
		return notFound("Agent session not found: " + cut(session))
	}
	return err
}

// --- sessions and transcripts ----------------------------------------------------------------

func (a API) listAgentSessions(ctx context.Context, call apigen.ListAgentSessionsCall) (none apigen.ListAgentSessionsAnswer, _ error) {
	id, err := a.readableAgent(ctx, call.ID())
	if err != nil {
		return none, err
	}
	sessions, err := a.reads().AgentSessions(ctx, id)
	return apigen.ListAgentSessions200(apigen.Response1{Sessions: utc(sessions)}), known(err, id.String(), "")
}

// GetAgentTranscript answers GET /workspaces/api/agents/{id}/sessions/{sessionId}/transcript.
func (a API) GetAgentTranscript(w http.ResponseWriter, r *http.Request) {
	id, err := a.readableAgent(r.Context(), r.PathValue("id"))
	var archive transcripthost.Archive
	if err == nil {
		archive, err = a.reads().AgentArchive(r.Context(), id)
		err = known(err, id.String(), "")
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.transcript(w, r, archive)
}

func (a API) listWorkspaceAgentSessions(ctx context.Context, call apigen.ListWorkspaceAgentSessionsCall) (none apigen.ListWorkspaceAgentSessionsAnswer, _ error) {
	id, err := call.ID()
	if err != nil {
		return none, calls.NoWorkspace(err)
	}
	agents, err := a.readableAgents(ctx, id)
	if err != nil {
		return none, err
	}
	sessions, err := a.reads().SessionsOf(agents)
	return apigen.ListWorkspaceAgentSessions200(apigen.Response1{Sessions: utc(sessions)}), known(err, "", "")
}

// GetWorkspaceAgentTranscript answers
// GET /workspaces/api/history/{id}/agent-sessions/{sessionId}/transcript.
func (a API) GetWorkspaceAgentTranscript(w http.ResponseWriter, r *http.Request) {
	raw := r.PathValue("id")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		a.fail(w, r, notFound("Workspace not found: "+cut(raw)))
		return
	}
	agents, err := a.readableAgents(r.Context(), id)
	var archive transcripthost.Archive
	if err == nil {
		archive, err = a.reads().ArchiveHolding(agents, r.PathValue("sessionId"))
	}
	if err != nil {
		a.fail(w, r, known(err, "", r.PathValue("sessionId")))
		return
	}
	a.transcript(w, r, archive)
}

// getProjectAgentLastAnswer is a project agent's last answer (qits-4851). Its text and time are
// null while it has said nothing since its last prompt, or has no session.
func (a API) getProjectAgentLastAnswer(ctx context.Context, call apigen.GetProjectAgentLastAnswerCall) (none apigen.GetProjectAgentLastAnswerAnswer, _ error) {
	name := call.Name()
	slug, err := a.ProjectSlug(ctx, call.ProjectID())
	if err != nil {
		a.log().Warn("a project's slug could not be read", "project", call.ProjectID(), "error", err)
		return none, calls.Refuse(http.StatusServiceUnavailable, "The project cannot be looked up now. Try again shortly.")
	}
	row, err := a.q().FindActiveProjectAgent(ctx, store.FindActiveProjectAgentParams{ProjectSlug: slug, AgentName: name})
	if errors.Is(err, pgx.ErrNoRows) {
		return none, notFound("The project has no agent " + cut(name))
	}
	if err != nil {
		return none, err
	}
	out := apigen.ProjectAgentAnswer{AgentID: row.ID.String(), SessionID: row.SessionID, Text: nil, At: nil}
	if row.SessionID != nil {
		archive, err := a.reads().AgentArchive(ctx, row.ID)
		if err != nil {
			return none, known(err, name, "")
		}
		answer, err := archive.LastAnswer(*row.SessionID)
		if err != nil {
			return none, known(err, name, "")
		}
		out.Text, out.At = answer.Text, answer.At
	}
	return apigen.GetProjectAgentLastAnswer200(out), nil
}

// transcript answers GetAgentTranscriptRequest.Response, {"lines": [...]}, streamed line by
// line. A session the archive does not hold, or one with no line, is 404: the session id is
// matched against the archive and never reaches a path.
func (a API) transcript(w http.ResponseWriter, r *http.Request, archive transcripthost.Archive) {
	session := r.PathValue("sessionId")
	started := false
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	err := archive.Lines(session, func(line string) error {
		if !started {
			started = true
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if _, err := io.WriteString(w, `{"lines":[`); err != nil {
				return err
			}
		} else if _, err := io.WriteString(w, ","); err != nil {
			return err
		}
		return enc.Encode(line)
	})
	switch {
	case errors.Is(err, transcripthost.ErrNoSession) || (err == nil && !started):
		a.fail(w, r, notFound("Agent session not found: "+cut(session)))
	case err != nil && !started:
		a.fail(w, r, known(err, "", session))
	case err != nil:
		a.log().Debug("a transcript answer stopped", "error", err)
	default:
		_, _ = io.WriteString(w, "]}")
	}
}

// utc answers the instants in UTC, as Java's Instant reads.
func utc(sessions []transcripthost.Session) []transcripthost.Session {
	for i := range sessions {
		sessions[i].StartedAt = utcp(sessions[i].StartedAt)
		sessions[i].EndedAt = utcp(sessions[i].EndedAt)
	}
	return sessions
}

func utcp(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// --- drafts ----------------------------------------------------------------------------------

// DraftView is WorkspacePromptDraftDto: an agent's prompt draft as the APIs answer it.
type DraftView = apigen.WorkspacePromptDraftDto

func viewOf(d store.AgentPromptDraft) DraftView {
	return DraftView{Content: d.Content, SerializedPrompt: d.SerializedPrompt, PromptVersion: d.PromptVersion,
		LastRunAt: utcp(d.LastRunAt), LastRunPromptVersion: d.LastRunPromptVersion, LastRunCommandID: d.LastRunCommandID,
		UpdatedAt: d.UpdatedAt.UTC()}
}

func (a API) getAgentPromptDraft(ctx context.Context, call apigen.GetAgentPromptDraftCall) (none apigen.GetAgentPromptDraftAnswer, _ error) {
	id, err := agentID(call.ID())
	if err != nil {
		return none, err
	}
	d, err := a.Prompts.GetDraft(ctx, id)
	return apigen.GetAgentPromptDraft200(apigen.Response19{Draft: viewOf(d)}), err
}

func (a API) saveAgentPromptDraft(ctx context.Context, call apigen.SaveAgentPromptDraftCall) (none apigen.SaveAgentPromptDraftAnswer, _ error) {
	// The cap counts UTF-8 bytes of the two strings; JSON escaping can make them up to six times
	// longer on the wire.
	b, err := calls.Body(bodies(6*a.Prompts.DraftMax()+64<<10), call.Body)
	if err != nil {
		return none, err
	}
	if b.Text != nil {
		if b.Content != nil || b.SerializedPrompt != nil {
			return none, badRequest("text stands for content and serializedPrompt: give it alone")
		}
		b.Content, b.SerializedPrompt = plainDraft(*b.Text)
	}
	if b.Content == nil {
		return none, badRequest("content must not be null")
	}
	id, err := a.boundAgent(ctx, call.ID())
	if err != nil {
		return none, err
	}
	d, err := a.Prompts.SaveDraft(ctx, id, *b.Content, b.SerializedPrompt)
	return apigen.SaveAgentPromptDraft200(apigen.Response18{Draft: viewOf(d)}), err
}

// plainDraft is the draft of a plain text: the text of the editor with nothing picked, and the
// prompt it stands for.
func plainDraft(text string) (content, serialized *string) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(struct { // a string does not fail
		Text   string   `json:"text"`
		Picked []string `json:"picked"`
	}{text, []string{}})
	c, s := strings.TrimSuffix(b.String(), "\n"), strings.TrimSpace(text)
	return &c, &s
}

func (a API) deleteAgentPromptDraft(ctx context.Context, call apigen.DeleteAgentPromptDraftCall) (none apigen.DeleteAgentPromptDraftAnswer, _ error) {
	id, err := a.boundAgent(ctx, call.ID())
	if err != nil {
		return none, err
	}
	return apigen.DeleteAgentPromptDraft204(), a.Prompts.DeleteDraft(ctx, id)
}

// --- images ----------------------------------------------------------------------------------

// ImageView is AddAttachmentRequest.Response: the row without its bytes.
type ImageView = apigen.Response16

// ImageData is WorkspacePromptAttachmentDataDto: the row with its bytes.
type ImageData = apigen.WorkspacePromptAttachmentDataDto

func imageOf(a store.AgentPromptAttachment) ImageView {
	return ImageView{ID: a.ID, MimeType: a.MimeType, Label: a.Label, Source: enum.Of(apigen.ParsePromptAttachmentSource, a.Source), CreatedAt: a.CreatedAt.UTC()}
}

func imageDataOf(a store.AgentPromptAttachment) ImageData {
	v := imageOf(a)
	return ImageData{ID: v.ID, MimeType: v.MimeType, Label: v.Label, Source: v.Source, CreatedAt: v.CreatedAt, DataBase64: base64.StdEncoding.EncodeToString(a.Bytes)}
}

// ListAgentPromptAttachments answers {"attachments": [...]}, oldest first, each with its bytes, read and written
// one image at a time.
func (a API) ListAgentPromptAttachments(w http.ResponseWriter, r *http.Request) {
	id, err := agentID(r.PathValue("id"))
	var ids []string
	if err == nil {
		ids, err = a.Prompts.AttachmentIDs(r.Context(), id)
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{"attachments":[`)
	enc := json.NewEncoder(w)
	first := true
	for _, aid := range ids {
		row, err := a.Prompts.Attachment(r.Context(), id, aid)
		if _, gone := prompts.AsRefusal(err); gone {
			continue // removed since the list was read
		}
		if err != nil {
			a.log().Warn("an attachment list stopped", "agent", id, "error", err)
			return
		}
		if !first {
			_, _ = io.WriteString(w, ",")
		}
		first = false
		if err := enc.Encode(imageDataOf(row)); err != nil {
			return
		}
	}
	_, _ = io.WriteString(w, "]}")
}

// image reads and checks an image body: label, source and data must not be blank. Its mimeType is
// the caller's guess and is not used: the bytes decide.
func (a API) image(read func(limit int64) (apigen.AddAttachmentRequest, error)) (prompts.Image, error) {
	// base64 is 4/3 of the bytes, and a JSON writer may escape every "/" as "\/".
	b, err := calls.Body(bodies(2*(a.Prompts.AttachmentMax()*4/3+4)+64<<10), read)
	if err != nil {
		return prompts.Image{}, err
	}
	for _, f := range []struct{ name, value string }{{"label", b.Label}, {"source", b.Source}, {"dataBase64", b.DataBase64}} {
		if blank(f.value) {
			return prompts.Image{}, badRequest(f.name + " must not be blank")
		}
	}
	return prompts.Image{Label: b.Label, Source: b.Source, Data: b.DataBase64}, nil
}

func (a API) addAgentPromptAttachment(ctx context.Context, call apigen.AddAgentPromptAttachmentCall) (none apigen.AddAgentPromptAttachmentAnswer, _ error) {
	img, err := a.image(call.Body)
	if err != nil {
		return none, err
	}
	id, err := a.boundAgent(ctx, call.ID())
	if err != nil {
		return none, err
	}
	row, err := a.Prompts.AddAttachment(ctx, id, img)
	return apigen.AddAgentPromptAttachment201(imageOf(row)), err
}

func (a API) updateAgentPromptAttachment(ctx context.Context, call apigen.UpdateAgentPromptAttachmentCall) (none apigen.UpdateAgentPromptAttachmentAnswer, _ error) {
	img, err := a.image(call.Body)
	if err != nil {
		return none, err
	}
	id, err := a.boundAgent(ctx, call.ID())
	if err != nil {
		return none, err
	}
	row, err := a.Prompts.UpdateAttachment(ctx, id, call.AttachmentID(), img)
	return apigen.UpdateAgentPromptAttachment200(imageOf(row)), err
}

// GetAgentPromptAttachmentContent answers the raw image, for browser and markdown image links. The
// type is the one the bytes were sniffed as: only image/png or image/jpeg.
func (a API) GetAgentPromptAttachmentContent(w http.ResponseWriter, r *http.Request) {
	id, err := agentID(r.PathValue("id"))
	var row store.AgentPromptAttachment
	if err == nil {
		row, err = a.Prompts.GetAttachment(r.Context(), id, r.PathValue("attachmentId"))
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", row.MimeType)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(row.Bytes)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(row.Bytes)
}

func (a API) deleteAgentPromptAttachment(ctx context.Context, call apigen.DeleteAgentPromptAttachmentCall) (none apigen.DeleteAgentPromptAttachmentAnswer, _ error) {
	id, err := a.boundAgent(ctx, call.ID())
	if err != nil {
		return none, err
	}
	return apigen.DeleteAgentPromptAttachment204(), a.Prompts.DeleteAttachment(ctx, id, call.AttachmentID())
}

// --- the desk binding (Java DeskBinding.requireAgent) --------------------------------------

// boundAgent is agentID for a write: a bound desk writes only for an agent whose repository is in
// its token's project. An unknown agent is left to the operation's 404; an agent whose project
// cannot be read counts as another's.
func (a API) boundAgent(ctx context.Context, raw string) (uuid.UUID, error) {
	id, err := agentID(raw)
	if err != nil || !desk.Bound(ctx) {
		return id, err
	}
	row, err := a.q().GetAgent(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return id, nil
	}
	if err == nil && !desk.InProject(ctx, a.projectOfRepository(ctx, row.Repository().Key())) {
		err = calls.Refuse(http.StatusForbidden, desk.OwnProject)
	}
	return id, err
}

// projectOfRepository is the slug of the project the registry puts the repository in, "" when it cannot say.
func (a API) projectOfRepository(ctx context.Context, id string) string {
	if id == "" || a.Repositories == nil {
		return ""
	}
	repo, found, err := a.Repositories.Find(ctx, id)
	if err != nil || !found {
		return ""
	}
	return repo.ProjectSlug
}

// --- whose sessions a caller reads (qits-4739) ---------------------------------------------

var errOtherSessions = calls.Refuse(http.StatusForbidden, "Agent sessions may be read only within the caller's own project.")

// ofItem is the slug of the project of a refinement session's work item, "" when that is the project its row
// names, or not known yet. The refinement sessions of every project share one workspace, and the row names
// that one's project (qits-5404).
func ofItem(a store.AgentWorktree) string {
	if a.TokenEntityQualifiedID == nil {
		return ""
	}
	slug := workids.ProjectOf(*a.TokenEntityQualifiedID)
	if a.ProjectSlug != nil && *a.ProjectSlug == slug {
		return ""
	}
	return slug
}

// projectOf is the project an agent belongs to, as desk.InProject takes it: that of a refinement session's
// work item, else the one its row names, else its repository's.
func projectOf(a store.AgentWorktree, ofRepository func(string) string) string {
	if slug := ofItem(a); slug != "" {
		return slug
	}
	if a.ProjectSlug != nil && *a.ProjectSlug != "" {
		return *a.ProjectSlug
	}
	return ofRepository(a.Repository().Key())
}

// readableAgent is the id of an agent whose sessions the caller may read: any agent for who
// reads every project's (desk.ReadsConversations), else one of the project its token names. Nothing of the archive is
// touched before this.
func (a API) readableAgent(ctx context.Context, raw string) (uuid.UUID, error) {
	id, err := agentID(raw)
	if err != nil || desk.ReadsConversations(ctx) {
		return id, err
	}
	row, err := a.q().GetAgent(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = known(transcripthost.ErrNoAgent, id.String(), "")
	}
	if err == nil && !desk.InProject(ctx, projectOf(row, func(repo string) string { return a.projectOfRepository(ctx, repo) })) {
		err = errOtherSessions
	}
	return id, err
}

// readableAgents are the agents of the history row id whose sessions the caller may read. The
// row must be of the caller's project, and so must each agent: a repository can move to another
// project, and an agent that names its own project stays with the old one. Of a row of another project a
// caller reads the refinement sessions of its own project's items alone.
func (a API) readableAgents(ctx context.Context, id int64) ([]store.AgentWorktree, error) {
	row, agents, err := a.reads().WorkspaceAgents(ctx, id)
	if err != nil || desk.ReadsConversations(ctx) {
		return agents, known(err, strconv.FormatInt(id, 10), "")
	}
	asked := map[string]string{} // each repository is looked up once
	ofRepository := func(repo string) string {
		project, ok := asked[repo]
		if !ok {
			project = a.projectOfRepository(ctx, repo)
			asked[repo] = project
		}
		return project
	}
	if !desk.InProject(ctx, ofRepository(row.Repository().Key())) {
		rooms := slices.DeleteFunc(agents, func(a store.AgentWorktree) bool {
			slug := ofItem(a)
			return slug == "" || !desk.InProject(ctx, slug)
		})
		if len(rooms) == 0 {
			return nil, errOtherSessions
		}
		return rooms, nil
	}
	own := []store.AgentWorktree{}
	for _, agent := range agents {
		project := projectOf(agent, ofRepository)
		if blank(project) { // it cannot be told whose this agent is
			return nil, errOtherSessions
		}
		if desk.InProject(ctx, project) {
			own = append(own, agent)
		}
	}
	return own, nil
}

// bodies is how a body of at most limit bytes is refused.
func bodies(limit int64) calls.Bodies {
	return calls.Bodies{Max: limit, None: "The request has no body.",
		Invalid: func(err error) string { return "The request body is not valid: " + cut(err.Error()) }}
}

func blank(s string) bool { return len(bytes.TrimSpace([]byte(s))) == 0 }

// cut bounds caller text echoed in a message.
func cut(s string) string { return calls.Cut(s, 64) }
