package agentapi

import (
	"net/http"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
)

// The project agents (qits-4851): qits-projects states the ones it wants.

func (h *handlers) projectAgents(w http.ResponseWriter, r *http.Request) {
	out, err := h.s.ProjectAgentsOf(r.Context(), r.PathValue("projectId"))
	h.answer(w, r, out, err)
}

func (h *handlers) wantProjectAgents(w http.ResponseWriter, r *http.Request) {
	var b agents.ProjectAgents
	if err := read(w, r, &b); err != nil {
		h.fail(w, r, err)
		return
	}
	out, err := h.s.WantProjectAgents(r.Context(), r.PathValue("projectId"), b)
	h.answer(w, r, out, err)
}
