package agents_test

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
)

// While qits-projects cannot tell a project's UUID, no token is minted or renewed without it: the token
// would lack the project for its whole life. What the slug answers goes on (qits-4950).
func TestWhileAProjectsUUIDCannotBeTold(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, slot := e.placed("w-first", "go")
	e.idleTurn(id)
	held := deref(e.row(id).CommissionedTokenID)

	e.repos.ProjectsDown = true
	unminted := e.dispatch("w-second", "go").Agent.AgentID
	if got := e.row(unminted); got.CommissionedTokenID != nil {
		t.Errorf("a token was minted without its project: %+v", got)
	}
	_, err := e.svc.RenewToken(ctx, uuid.MustParse(id), true, "alice")
	refusal(t, err, http.StatusServiceUnavailable)
	if got := deref(e.row(id).CommissionedTokenID); got != held {
		t.Errorf("the token held is %q, was %q", got, held)
	}
	for _, project := range []string{"qits", projectID} {
		if project == projectID {
			e.exec(`update agent_worktree set project_id = $1, project_slug = 'qits' where id = $2`, projectID, id)
		}
		if list, err := e.svc.List(ctx, nil, nil, nil, project); err != nil || len(list) != 2 {
			t.Errorf("the agents of %s: %+v %v", project, list, err)
		}
	}
	if project, found, err := e.svc.ProjectOfAgent(ctx, uuid.MustParse(id)); project != "" || !found || err != nil {
		t.Errorf("a desk is told the project %q %v %v", project, found, err)
	}
	if projects, err := e.svc.ProjectsOfWork(ctx, "w-first"); err != nil || !slices.Equal(projects, []string{""}) {
		t.Errorf("a desk is told the projects %q %v", projects, err)
	}
	e.frame(slot, id, "WORKING", "UserPromptSubmit", ptr(false))
	e.frame(slot, id, "IDLE", "Notification", ptr(true))
	e.idle()
	events := e.payloads(agents.EventActivityChanged)
	if len(events) == 0 {
		t.Error("no activity was announced")
	}
	for _, p := range events {
		if p["projectId"] != "qits" || p["projectSlug"] != "qits" {
			t.Errorf("the event %v", p)
		}
	}

	e.repos.ProjectsDown = false
	if _, err := e.svc.RenewToken(ctx, uuid.MustParse(id), true, "alice"); err != nil {
		t.Fatal(err)
	}
	if got := deref(e.row(id).CommissionedTokenID); got == held {
		t.Error("the token was not renewed")
	}
	if slices.Contains(e.tokens.projects, "") {
		t.Errorf("tokens minted for the projects %q", e.tokens.projects)
	}
}
