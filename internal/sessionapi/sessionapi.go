// Package sessionapi is the HTTP side of an agent's prompt draft, its images, and the sessions
// and transcripts its daemon shipped (qits-3345): the routes of the Java
// WorkspacePromptDraftController, WorkspacePromptAttachmentController, the session routes of
// AgentController and the agent-session routes of WorkspaceHistoryController. The role checks
// are the route table's (internal/api); this package adds the desk binding and the bodies.
//
// Who may do what, beyond the roles: a delivery desk writes a draft or an image only of an agent
// of its own project, and every reader reads any agent's draft and images, as in Java. Sessions and
// transcripts are read by admin, admin-agent and system of every project, and by everybody else,
// an agent and the desk, only of the project their token names (qits-4739).
package sessionapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/prompts"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/transcripthost"
)

const (
	agents  = "/workspaces/api/agents/{id}"
	history = "/workspaces/api/history/{id}"
	draft   = agents + "/prompt-draft"
	// projectAgent is a project's own agent, by its name (qits-4851).
	projectAgent = "/workspaces/api/projects/{projectId}/agents/{name}"
	images       = agents + "/prompt-attachments"
	image        = images + "/{attachmentId}"
)

// Options are what the routes use.
type Options struct {
	DB lifecycle.DB
	// Prompts is the drafts and images.
	Prompts *prompts.Service
	// Transcripts is the transcript store the session routes read.
	Transcripts *transcripthost.Store
	// Repositories names an agent's project, for the desk binding and the session reads.
	Repositories lifecycle.Repositories
	Log          *slog.Logger
}

// Handlers are the built routes, by their ServeMux pattern, for app.Deps.
func Handlers(o Options) map[string]http.Handler {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	h := &handlers{o: o, q: store.New(o.DB),
		reads: transcripthost.Reads{Queries: store.New(o.DB), Store: o.Transcripts}}
	return map[string]http.Handler{
		"GET " + agents + "/sessions":                               http.HandlerFunc(h.agentSessions),
		"GET " + agents + "/sessions/{sessionId}/transcript":        http.HandlerFunc(h.agentTranscript),
		"GET " + projectAgent + "/last-answer":                      http.HandlerFunc(h.lastAnswer),
		"GET " + history + "/agent-sessions":                        http.HandlerFunc(h.workspaceSessions),
		"GET " + history + "/agent-sessions/{sessionId}/transcript": http.HandlerFunc(h.workspaceTranscript),
		"GET " + draft:              http.HandlerFunc(h.getDraft),
		"PUT " + draft:              http.HandlerFunc(h.saveDraft),
		"DELETE " + draft:           http.HandlerFunc(h.deleteDraft),
		"GET " + images:             http.HandlerFunc(h.listImages),
		"POST " + images:            http.HandlerFunc(h.addImage),
		"PUT " + image:              http.HandlerFunc(h.updateImage),
		"GET " + image + "/content": http.HandlerFunc(h.imageContent),
		"DELETE " + image:           http.HandlerFunc(h.deleteImage),
	}
}

type handlers struct {
	o     Options
	q     *store.Queries
	reads transcripthost.Reads
}

// agentID reads the {id} path parameter: a UUID, else 404 as Java's AgentController.agentId.
func agentID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	raw := r.PathValue("id")
	id, err := uuid.Parse(raw)
	if err != nil || len(raw) != 36 {
		problem(w, http.StatusNotFound, "Agent not found: "+cut(raw))
		return uuid.Nil, false
	}
	return id, true
}

// rowID reads a history {id}: a workspace row number, else 404.
func rowID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	raw := r.PathValue("id")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		problem(w, http.StatusNotFound, "Workspace not found: "+cut(raw))
		return 0, false
	}
	return id, true
}

// --- sessions and transcripts ----------------------------------------------------------------

// sessionsAnswer is ListAgentSessionsRequest.Response.
type sessionsAnswer struct {
	Sessions []transcripthost.Session `json:"sessions"`
}

func (h *handlers) agentSessions(w http.ResponseWriter, r *http.Request) {
	id, ok := h.readableAgent(w, r)
	if !ok {
		return
	}
	sessions, err := h.reads.AgentSessions(r.Context(), id)
	if err != nil {
		h.fail(w, r, err, id.String())
		return
	}
	app.JSON(w, http.StatusOK, sessionsAnswer{Sessions: utc(sessions)})
}

func (h *handlers) agentTranscript(w http.ResponseWriter, r *http.Request) {
	id, ok := h.readableAgent(w, r)
	if !ok {
		return
	}
	archive, err := h.reads.AgentArchive(r.Context(), id)
	if err != nil {
		h.fail(w, r, err, id.String())
		return
	}
	h.transcript(w, r, archive)
}

func (h *handlers) workspaceSessions(w http.ResponseWriter, r *http.Request) {
	agents, ok := h.readableAgents(w, r)
	if !ok {
		return
	}
	sessions, err := h.reads.SessionsOf(agents)
	if err != nil {
		h.fail(w, r, err, "")
		return
	}
	app.JSON(w, http.StatusOK, sessionsAnswer{Sessions: utc(sessions)})
}

func (h *handlers) workspaceTranscript(w http.ResponseWriter, r *http.Request) {
	agents, ok := h.readableAgents(w, r)
	if !ok {
		return
	}
	archive, err := h.reads.ArchiveHolding(agents, r.PathValue("sessionId"))
	if err != nil {
		h.fail(w, r, err, "")
		return
	}
	h.transcript(w, r, archive)
}

// lastAnswerView is a project agent's last answer (qits-4851). Text and At are null while it has
// said nothing since its last prompt, or has no session.
type lastAnswerView struct {
	AgentID   string  `json:"agentId"`
	SessionID *string `json:"sessionId"`
	Text      *string `json:"text"`
	At        *string `json:"at"`
}

func (h *handlers) lastAnswer(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	a, err := h.q.FindActiveProjectAgent(r.Context(), store.FindActiveProjectAgentParams{ProjectID: r.PathValue("projectId"), AgentName: name})
	if errors.Is(err, pgx.ErrNoRows) {
		problem(w, http.StatusNotFound, "The project has no agent "+cut(name))
		return
	}
	if err != nil {
		h.fail(w, r, err, name)
		return
	}
	out := lastAnswerView{AgentID: a.ID.String(), SessionID: a.SessionID}
	if a.SessionID != nil {
		archive, err := h.reads.AgentArchive(r.Context(), a.ID)
		if err != nil {
			h.fail(w, r, err, name)
			return
		}
		answer, err := archive.LastAnswer(*a.SessionID)
		if err != nil {
			h.fail(w, r, err, name)
			return
		}
		out.Text, out.At = answer.Text, answer.At
	}
	app.JSON(w, http.StatusOK, out)
}

// transcript answers GetAgentTranscriptRequest.Response, {"lines": [...]}, streamed line by
// line. A session the archive does not hold, or one with no line, is 404: the session id is
// matched against the archive and never reaches a path.
func (h *handlers) transcript(w http.ResponseWriter, r *http.Request, archive transcripthost.Archive) {
	session := r.PathValue("sessionId")
	notFound := func() { problem(w, http.StatusNotFound, "Agent session not found: "+cut(session)) }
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
		notFound()
	case err != nil && !started:
		h.fail(w, r, err, "")
	case err != nil:
		h.o.Log.Debug("a transcript answer stopped", "error", err)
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
type DraftView struct {
	Content              string     `json:"content"`
	SerializedPrompt     *string    `json:"serializedPrompt"`
	PromptVersion        int64      `json:"promptVersion"`
	LastRunAt            *time.Time `json:"lastRunAt"`
	LastRunPromptVersion *int64     `json:"lastRunPromptVersion"`
	LastRunCommandID     *string    `json:"lastRunCommandId"`
	UpdatedAt            time.Time  `json:"updatedAt"`
}

type draftAnswer struct {
	Draft DraftView `json:"draft"`
}

func viewOf(d store.AgentPromptDraft) draftAnswer {
	return draftAnswer{Draft: DraftView{Content: d.Content, SerializedPrompt: d.SerializedPrompt, PromptVersion: d.PromptVersion,
		LastRunAt: utcp(d.LastRunAt), LastRunPromptVersion: d.LastRunPromptVersion, LastRunCommandID: d.LastRunCommandID,
		UpdatedAt: d.UpdatedAt.UTC()}}
}

func (h *handlers) getDraft(w http.ResponseWriter, r *http.Request) {
	id, ok := agentID(w, r)
	if !ok {
		return
	}
	d, err := h.o.Prompts.GetDraft(r.Context(), id)
	if err != nil {
		h.fail(w, r, err, "")
		return
	}
	app.JSON(w, http.StatusOK, viewOf(d))
}

func (h *handlers) saveDraft(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Content          *string `json:"content"`
		SerializedPrompt *string `json:"serializedPrompt"`
		Text             *string `json:"text"`
	}
	// The cap counts UTF-8 bytes of the two strings; JSON escaping can make them up to six times
	// longer on the wire.
	if !h.read(w, r, &body, 6*h.o.Prompts.DraftMax()+64<<10) {
		return
	}
	if body.Text != nil {
		if body.Content != nil || body.SerializedPrompt != nil {
			problem(w, http.StatusBadRequest, "text stands for content and serializedPrompt: give it alone")
			return
		}
		body.Content, body.SerializedPrompt = plainDraft(*body.Text)
	}
	if body.Content == nil {
		problem(w, http.StatusBadRequest, "content must not be null")
		return
	}
	id, ok := agentID(w, r)
	if !ok || !h.bound(w, r, id) {
		return
	}
	d, err := h.o.Prompts.SaveDraft(r.Context(), id, *body.Content, body.SerializedPrompt)
	if err != nil {
		h.fail(w, r, err, "")
		return
	}
	app.JSON(w, http.StatusOK, viewOf(d))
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

func (h *handlers) deleteDraft(w http.ResponseWriter, r *http.Request) {
	id, ok := agentID(w, r)
	if !ok || !h.bound(w, r, id) {
		return
	}
	if err := h.o.Prompts.DeleteDraft(r.Context(), id); err != nil {
		h.fail(w, r, err, "")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- images ----------------------------------------------------------------------------------

// ImageView is AddAttachmentRequest.Response: the row without its bytes.
type ImageView struct {
	ID        string    `json:"id"`
	MimeType  string    `json:"mimeType"`
	Label     string    `json:"label"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"createdAt"`
}

// ImageData is WorkspacePromptAttachmentDataDto: the row with its bytes.
type ImageData struct {
	ImageView
	DataBase64 string `json:"dataBase64"`
}

func imageOf(a store.AgentPromptAttachment) ImageView {
	return ImageView{ID: a.ID, MimeType: a.MimeType, Label: a.Label, Source: a.Source, CreatedAt: a.CreatedAt.UTC()}
}

// listImages answers {"attachments": [...]}, oldest first, each with its bytes, read and written
// one image at a time.
func (h *handlers) listImages(w http.ResponseWriter, r *http.Request) {
	id, ok := agentID(w, r)
	if !ok {
		return
	}
	ids, err := h.o.Prompts.AttachmentIDs(r.Context(), id)
	if err != nil {
		h.fail(w, r, err, "")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{"attachments":[`)
	enc := json.NewEncoder(w)
	first := true
	for _, aid := range ids {
		a, err := h.o.Prompts.Attachment(r.Context(), id, aid)
		if _, gone := prompts.AsRefusal(err); gone {
			continue // removed since the list was read
		}
		if err != nil {
			h.o.Log.Warn("an attachment list stopped", "agent", id, "error", err)
			return
		}
		if !first {
			_, _ = io.WriteString(w, ",")
		}
		first = false
		if err := enc.Encode(ImageData{ImageView: imageOf(a), DataBase64: base64.StdEncoding.EncodeToString(a.Bytes)}); err != nil {
			return
		}
	}
	_, _ = io.WriteString(w, "]}")
}

// imageBody is AddAttachmentRequest. mimeType is the caller's guess and is not used: the bytes
// decide.
type imageBody struct {
	MimeType   *string `json:"mimeType"`
	Label      *string `json:"label"`
	Source     *string `json:"source"`
	DataBase64 *string `json:"dataBase64"`
}

// readImage reads and checks an image body: label, source and data must not be blank.
func (h *handlers) readImage(w http.ResponseWriter, r *http.Request) (prompts.Image, bool) {
	var body imageBody
	// base64 is 4/3 of the bytes, and a JSON writer may escape every "/" as "\/".
	if !h.read(w, r, &body, 2*(h.o.Prompts.AttachmentMax()*4/3+4)+64<<10) {
		return prompts.Image{}, false
	}
	for _, f := range []struct {
		name  string
		value *string
	}{{"label", body.Label}, {"source", body.Source}, {"dataBase64", body.DataBase64}} {
		if f.value == nil || blank(*f.value) {
			problem(w, http.StatusBadRequest, f.name+" must not be blank")
			return prompts.Image{}, false
		}
	}
	return prompts.Image{Label: *body.Label, Source: *body.Source, Data: *body.DataBase64}, true
}

func (h *handlers) addImage(w http.ResponseWriter, r *http.Request) {
	img, ok := h.readImage(w, r)
	if !ok {
		return
	}
	id, ok := agentID(w, r)
	if !ok || !h.bound(w, r, id) {
		return
	}
	a, err := h.o.Prompts.AddAttachment(r.Context(), id, img)
	if err != nil {
		h.fail(w, r, err, "")
		return
	}
	app.JSON(w, http.StatusCreated, imageOf(a))
}

func (h *handlers) updateImage(w http.ResponseWriter, r *http.Request) {
	img, ok := h.readImage(w, r)
	if !ok {
		return
	}
	id, ok := agentID(w, r)
	if !ok || !h.bound(w, r, id) {
		return
	}
	a, err := h.o.Prompts.UpdateAttachment(r.Context(), id, r.PathValue("attachmentId"), img)
	if err != nil {
		h.fail(w, r, err, "")
		return
	}
	app.JSON(w, http.StatusOK, imageOf(a))
}

// imageContent answers the raw image, for browser and markdown image links. The type is the one
// the bytes were sniffed as: only image/png or image/jpeg.
func (h *handlers) imageContent(w http.ResponseWriter, r *http.Request) {
	id, ok := agentID(w, r)
	if !ok {
		return
	}
	a, err := h.o.Prompts.GetAttachment(r.Context(), id, r.PathValue("attachmentId"))
	if err != nil {
		h.fail(w, r, err, "")
		return
	}
	w.Header().Set("Content-Type", a.MimeType)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(a.Bytes)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(a.Bytes)
}

func (h *handlers) deleteImage(w http.ResponseWriter, r *http.Request) {
	id, ok := agentID(w, r)
	if !ok || !h.bound(w, r, id) {
		return
	}
	if err := h.o.Prompts.DeleteAttachment(r.Context(), id, r.PathValue("attachmentId")); err != nil {
		h.fail(w, r, err, "")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- the desk binding (Java DeskBinding.requireAgent) --------------------------------------

// bound refuses a delivery desk acting on an agent of another project: a caller with qits:desk
// or qits:desk-admin and none of admin, admin-agent and system may write only for an agent whose
// repository is in its token's project. An unknown agent is left to the route's 404; an agent
// whose project cannot be read counts as another's.
func (h *handlers) bound(w http.ResponseWriter, r *http.Request, id uuid.UUID) bool {
	if !desk.Bound(r) {
		return true
	}
	a, err := h.q.GetAgent(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return true
	}
	if err != nil {
		h.fail(w, r, err, "")
		return false
	}
	if !desk.InProject(r, h.projectOfRepository(r, a.RepositoryID)) {
		problem(w, http.StatusForbidden, desk.OwnProject)
		return false
	}
	return true
}

// projectOfRepository is the project the registry puts the repository in, "" when it cannot say.
func (h *handlers) projectOfRepository(r *http.Request, id string) string {
	if id == "" || h.o.Repositories == nil {
		return ""
	}
	repo, found, err := h.o.Repositories.Find(r.Context(), id)
	if err != nil || !found {
		return ""
	}
	return repo.ProjectID
}

// --- whose sessions a caller reads (qits-4739) ---------------------------------------------

const ownSessions = "Agent sessions may be read only within the caller's own project."

// projectOf is the project an agent belongs to: the one its row names, else its repository's.
func projectOf(a store.AgentWorktree, ofRepository func(string) string) string {
	if a.ProjectID != nil {
		return *a.ProjectID
	}
	return ofRepository(a.RepositoryID)
}

// readableAgent is the {id} of an agent whose sessions the caller may read: any agent for admin,
// admin-agent and system, else one of the project its token names. Nothing of the archive is
// touched before this.
func (h *handlers) readableAgent(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, ok := agentID(w, r)
	if !ok || desk.Unbound(r) {
		return id, ok
	}
	a, err := h.q.GetAgent(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = transcripthost.ErrNoAgent
	}
	if err != nil {
		h.fail(w, r, err, id.String())
		return uuid.Nil, false
	}
	if !desk.InProject(r, projectOf(a, func(repo string) string { return h.projectOfRepository(r, repo) })) {
		problem(w, http.StatusForbidden, ownSessions)
		return uuid.Nil, false
	}
	return id, true
}

// readableAgents are the agents of the history row {id} whose sessions the caller may read. The
// row must be of the caller's project, and so must each agent: a repository can move to another
// project, and an agent that names its own project stays with the old one.
func (h *handlers) readableAgents(w http.ResponseWriter, r *http.Request) ([]store.AgentWorktree, bool) {
	id, ok := rowID(w, r)
	if !ok {
		return nil, false
	}
	row, agents, err := h.reads.WorkspaceAgents(r.Context(), id)
	if err != nil {
		h.fail(w, r, err, strconv.FormatInt(id, 10))
		return nil, false
	}
	if desk.Unbound(r) {
		return agents, true
	}
	asked := map[string]string{} // each repository is looked up once
	ofRepository := func(repo string) string {
		project, ok := asked[repo]
		if !ok {
			project = h.projectOfRepository(r, repo)
			asked[repo] = project
		}
		return project
	}
	if !desk.InProject(r, ofRepository(row.RepositoryID)) {
		problem(w, http.StatusForbidden, ownSessions)
		return nil, false
	}
	own := []store.AgentWorktree{}
	for _, a := range agents {
		project := projectOf(a, ofRepository)
		if blank(project) { // it cannot be told whose this agent is
			problem(w, http.StatusForbidden, ownSessions)
			return nil, false
		}
		if desk.InProject(r, project) {
			own = append(own, a)
		}
	}
	return own, true
}

// --- answers ---------------------------------------------------------------------------------

// read decodes a JSON body of at most limit bytes into v: 413 over it, 400 when it is not one.
func (h *handlers) read(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			problem(w, http.StatusRequestEntityTooLarge, "The request body is too large.")
		} else {
			problem(w, http.StatusBadRequest, "The request body could not be read.")
		}
		return false
	}
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		problem(w, http.StatusBadRequest, "The request has no body.")
		return false
	}
	if err := json.Unmarshal(raw, v); err != nil {
		problem(w, http.StatusBadRequest, "The request body is not valid: "+cut(err.Error()))
		return false
	}
	return true
}

// fail answers an error: a refusal as it says, a missing agent, workspace or session as 404,
// anything else 500 with nothing of its detail.
func (h *handlers) fail(w http.ResponseWriter, r *http.Request, err error, id string) {
	if rf, ok := prompts.AsRefusal(err); ok {
		problem(w, rf.Status, rf.Message)
		return
	}
	switch {
	case errors.Is(err, transcripthost.ErrNoAgent):
		problem(w, http.StatusNotFound, "Agent not found: "+id)
		return
	case errors.Is(err, transcripthost.ErrNoWorkspace):
		problem(w, http.StatusNotFound, "Workspace not found: "+id)
		return
	case errors.Is(err, transcripthost.ErrNoSession):
		problem(w, http.StatusNotFound, "Agent session not found: "+cut(r.PathValue("sessionId")))
		return
	case httpx.CallerGone(r, err):
		return
	}
	h.o.Log.Error("a session or prompt request failed", "path", r.URL.Path, "error", err)
	problem(w, http.StatusInternalServerError, "The request could not be completed.")
}

func problem(w http.ResponseWriter, status int, message string) {
	app.JSON(w, status, app.Problem{Message: message})
}

func blank(s string) bool { return len(bytes.TrimSpace([]byte(s))) == 0 }

// cut bounds caller text echoed in a message.
func cut(s string) string {
	if len(s) > 64 {
		return s[:64]
	}
	return s
}
