package waits_test

import (
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// A wait stays its holder's when the holder's token is replaced by one without the claim project, and by one
// with it after a rollback: listed, counted, and it fires for the holder.
func TestAWaitOutlivesTheReplacementOfItsHoldersToken(t *testing.T) {
	const qits = lifecycletest.PlatformProjectID
	type holder struct {
		// token is that of the holder with the subject and the project claim (nil: none), stored on its row.
		token func(t *testing.T, s *apiServer, project any, subject string) string
		agent uuid.UUID // whose row is woken; none for the desk
		event string    // that announces the close
	}
	withSubject := func(s *apiServer, t *testing.T, id uuid.UUID, subject string) {
		s.exec(t, "update agent_worktree set commissioned_token_subject = $2 where id = $1", id, subject)
	}
	workspaceToken := func(id uuid.UUID) func(*testing.T, *apiServer, any, string) string {
		return func(t *testing.T, s *apiServer, project any, subject string) string {
			withSubject(s, t, id, subject)
			return s.bearer(t, subject, map[string]any{"context_kind": "workspace", "agent": id.String(), "agent_id": id.String(), "project": project}, "qits:agent")
		}
	}
	makes := map[string]func(t *testing.T, s *apiServer) holder{
		"the desk": func(t *testing.T, s *apiServer) holder {
			return holder{event: waits.NameDeskWaitClosed, token: func(t *testing.T, s *apiServer, project any, subject string) string {
				return s.bearer(t, subject, map[string]any{"context_kind": "desk-delivery", "agent_id": uuid.NewString(), "project": project}, "qits:agent", "qits:desk", "qits:desk-admin")
			}}
		},
		"a dispatched agent": func(t *testing.T, s *apiServer) holder {
			id := uuid.New()
			s.agent(t, id, lifecycletest.RepoID, "")
			return holder{agent: id, event: waits.NameAgentWaitClosed, token: workspaceToken(id)}
		},
		"an ad-hoc agent": func(t *testing.T, s *apiServer) holder {
			id := s.adhocAgent(t)
			return holder{agent: id, event: waits.NameAgentWaitClosed, token: workspaceToken(id)}
		},
		// qits-idp keeps its subject.
		"a standing agent": func(t *testing.T, s *apiServer) holder {
			id := s.standing(t, developer, ptr(qits), "qits")
			return holder{agent: id, event: waits.NameProjectAgentWaitClosed, token: func(t *testing.T, s *apiServer, project any, _ string) string {
				return s.bearer(t, developer, map[string]any{"context_kind": "project-agent", "agent_id": id.String(), "project": project}, "qits:agent")
			}}
		},
	}
	for name, makeHolder := range makes {
		for way, projects := range map[string][2]any{"the claim goes": {qits, nil}, "the claim comes back": {nil, qits}} {
			t.Run(name+", "+way, func(t *testing.T) {
				s := startAPI(t)
				h := makeHolder(t, s)
				work := item(s, qits, "TICKET")
				body := aWait()
				if name == "a standing agent" {
					body["work"] = work.QualifiedID
				}
				declared := s.do(t, http.MethodPost, anyWaits, h.token(t, s, projects[0], "tok-first"), body)
				want(t, declared, 201)
				id := declared.json(t)["id"].(string)

				after := h.token(t, s, projects[1], "tok-second")
				if got := ids(t, s.do(t, http.MethodGet, anyWaits+"?state=OPEN", after, nil)); !slices.Equal(got, []string{id}) {
					t.Fatalf("listed %v, want %s", got, id)
				}
				if n, err := s.svc.OnEvent(t.Context(), "e-1", "ReleaseRequestStateChanged", nil, `{"releaseRequestQualifiedId":"42","state":"FINALIZED"}`); n == 0 || err != nil { // a standing agent counts twice
					t.Fatalf("not matched: %v", err)
				}
				if got := ids(t, s.do(t, http.MethodGet, anyWaits+"?state=MATCHED", after, nil)); !slices.Equal(got, []string{id}) {
					t.Errorf("matched %v, want %s", got, id)
				}
				closed := slices.DeleteFunc(s.svc.Bus.(*testkit.Bus).Snapshot(), func(e eventstream.Event) bool { return e.Name != h.event })
				if len(closed) != 1 {
					t.Errorf("%d closes announced", len(closed))
				}
				if h.agent == uuid.Nil {
					return
				}
				a, err := s.q.GetAgent(t.Context(), h.agent)
				if err != nil || a.PendingText == nil {
					t.Fatalf("not woken: %v", err)
				}
				contains(t, *a.PendingText, "release-request 42")
			})
		}
	}
}
