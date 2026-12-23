package agentapi

import (
	"net/http"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

// The ad-hoc agents' API (qits-4755): a person creates and runs agents in a
// workspace on their own machine. The caller is the leader; each verb reaches
// only their own agents, and no answer holds a secret.

// credentialCLI is the credential_type of a person's own CLI sign-in.
const credentialCLI = "cli"

const (
	// CodeAdhocPersonOnly refuses a caller that is not a person's own sign-in.
	CodeAdhocPersonOnly = "ADHOC_PERSON_ONLY"
	adhocPersonOnly     = "Only a person signed in with the qits CLI may lead ad-hoc agents."
)

func (h *handlers) adhocRoutes() map[string]http.Handler {
	const base = prefix + "/adhoc/agents"
	return map[string]http.Handler{
		"GET " + base:                    h.leader(h.adhocList),
		"POST " + base:                   h.leader(h.adhocCreate),
		"GET " + base + "/{id}":          h.leader(h.adhocGet),
		"POST " + base + "/{id}/start":   h.leader(h.asAdmin(h.adhocStart)),
		"POST " + base + "/{id}/stop":    h.leader(h.adhocStop),
		"POST " + base + "/{id}/replace": h.leader(h.asAdmin(h.adhocReplace)),
		"DELETE " + base + "/{id}":       h.leader(h.adhocRemove),
	}
}

// person is the caller's subject when the token is a person's own CLI
// sign-in, else "": no agent, desk, service, browser session or delegated
// token, as qits-system asks of whoever claims an ad-hoc lease.
func person(r *http.Request) string {
	c := auth.ClaimsFrom(r.Context())
	if c == nil || c.CredentialType != credentialCLI || c.ContextKind != "" || len(c.Act) > 0 || c.HasRole(auth.RoleSystem) {
		return ""
	}
	return strings.TrimSpace(c.Subject)
}

// leader hands next the person who calls, and refuses everyone else.
func (h *handlers) leader(next func(w http.ResponseWriter, r *http.Request, leader string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := person(r)
		if p == "" {
			h.fail(w, r, &lifecycle.Refusal{Status: http.StatusForbidden, Code: CodeAdhocPersonOnly, Message: adhocPersonOnly})
			return
		}
		next(w, r, p)
	})
}

// asAdmin lets a leader start an admin agent only while they hold qits:admin.
// An agent's sort never changes, so it may be read ahead of the call.
func (h *handlers) asAdmin(next func(w http.ResponseWriter, r *http.Request, leader string)) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, leader string) {
		a, err := h.s.AdhocAgent(r.Context(), leader, r.PathValue("id"))
		if err == nil {
			err = agents.MayUseAdmin(a.Admin, auth.ClaimsFrom(r.Context()))
		}
		if err != nil {
			h.fail(w, r, err)
			return
		}
		next(w, r, leader)
	}
}

type adhocList struct {
	Agents []agents.AdhocAgent `json:"agents"`
}

func (h *handlers) adhocList(w http.ResponseWriter, r *http.Request, leader string) {
	list, err := h.s.AdhocAgents(r.Context(), leader)
	h.answer(w, r, adhocList{list}, err)
}

type adhocCreateRequest struct {
	ProjectID   *string `json:"projectId"`
	Name        *string `json:"name"`
	WorkspaceID *string `json:"workspaceId"`
	WorkID      *string `json:"workId"`
	Harness     *string `json:"harness"`
	Admin       bool    `json:"admin"`
}

func (h *handlers) adhocCreate(w http.ResponseWriter, r *http.Request, leader string) {
	var b adhocCreateRequest
	if err := read(w, r, &b); err != nil {
		h.fail(w, r, err)
		return
	}
	if err := agents.MayUseAdmin(b.Admin, auth.ClaimsFrom(r.Context())); err != nil { // leader checked that it is a person
		h.fail(w, r, err)
		return
	}
	if err := required("projectId", b.ProjectID); err != nil {
		h.fail(w, r, err)
		return
	}
	if strings.TrimSpace(str(b.WorkID)) != "" {
		if err := workItem(b.WorkID); err != nil {
			h.fail(w, r, err)
			return
		}
	}
	harness, err := harnessOf(b.Harness)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	a, err := h.s.CreateAdhoc(r.Context(), agents.AdhocRequest{Leader: leader, By: principal(r), ProjectID: *b.ProjectID,
		Name: str(b.Name), Workspace: str(b.WorkspaceID), WorkID: str(b.WorkID), Harness: harness, Admin: b.Admin})
	h.answer(w, r, a, err)
}

func (h *handlers) adhocGet(w http.ResponseWriter, r *http.Request, leader string) {
	a, err := h.s.AdhocAgent(r.Context(), leader, r.PathValue("id"))
	h.answer(w, r, a, err)
}

func (h *handlers) adhocStart(w http.ResponseWriter, r *http.Request, leader string) {
	a, err := h.s.StartAdhoc(r.Context(), leader, r.PathValue("id"), principal(r))
	h.answer(w, r, a, err)
}

func (h *handlers) adhocStop(w http.ResponseWriter, r *http.Request, leader string) {
	a, err := h.s.StopAdhoc(r.Context(), leader, r.PathValue("id"), principal(r))
	h.answer(w, r, a, err)
}

func (h *handlers) adhocReplace(w http.ResponseWriter, r *http.Request, leader string) {
	a, err := h.s.ReplaceAdhoc(r.Context(), leader, r.PathValue("id"), principal(r))
	h.answer(w, r, a, err)
}

func (h *handlers) adhocRemove(w http.ResponseWriter, r *http.Request, leader string) {
	force := false
	if v := r.URL.Query().Get("force"); v != "" {
		var err error
		if force, err = strconv.ParseBool(v); err != nil {
			h.fail(w, r, &lifecycle.Refusal{Status: http.StatusBadRequest, Message: "force must be true or false"})
			return
		}
	}
	a, err := h.s.RemoveAdhoc(r.Context(), leader, r.PathValue("id"), force, principal(r))
	h.answer(w, r, a, err)
}
