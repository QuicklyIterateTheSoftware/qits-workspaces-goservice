package waits_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// Callers whose token names no project (qits-5427): their waits are those they
// had with the claim.

// asPlatformDesk is the platform's delivery desk, by its token's project claim or, for nil, without one.
func asPlatformDesk(t *testing.T, s *apiServer, project any) string {
	return s.bearer(t, "desk-delivery-qits", map[string]any{"project": project, "context_kind": "desk-delivery"},
		"qits:agent", "qits:desk", "qits:desk-admin")
}

func ids(t *testing.T, a answer) []string {
	t.Helper()
	want(t, a, 200)
	out := []string{}
	for _, w := range a.waits(t) {
		out = append(out, w.(map[string]any)["id"].(string))
	}
	slices.Sort(out)
	return out
}

func TestTheDesksWaitsAreTheSameWithAndWithoutTheClaim(t *testing.T) {
	const qits = lifecycletest.PlatformProjectID
	s := startAPI(t)
	named, bare := asPlatformDesk(t, s, qits), asPlatformDesk(t, s, nil)
	blank := asPlatformDesk(t, s, " ")
	session := s.bearer(t, "desk-session-qits", map[string]any{"context_kind": "desk-session"}, "qits:agent", "qits:desk-admin")
	all := []string{named, bare, blank, session}
	doors := []string{anyWaits, anyWaits + "?desk=" + qits, deskWaits(qits)}

	// With the project's UUID beside the slug and without it, which decides nothing.
	for _, bareRows := range []bool{false, true} {
		made := []string{}
		for _, bearer := range all {
			for _, door := range []string{anyWaits, deskWaits(qits)} {
				r := s.do(t, http.MethodPost, door, bearer, aWait())
				want(t, r, 201)
				made = append(made, r.json(t)["id"].(string))
			}
		}
		slices.Sort(made)
		if bareRows {
			s.exec(t, "update agent_wait set desk_project_id = null")
		}
		for _, bearer := range all {
			for _, door := range doors {
				if got := ids(t, s.do(t, http.MethodGet, door, bearer, nil)); !slices.Equal(got, made) {
					t.Errorf("%s: %v, want %v", door, got, made)
				}
			}
			// Counted together: eight are the most.
			want(t, s.do(t, http.MethodPost, anyWaits, bearer, aWait()), 409)
		}
		// Each cancels what another declared.
		for i, id := range made {
			r := s.do(t, http.MethodDelete, []string{anyWaits + "/" + id, deskWaits(qits) + "/" + id}[i%2], all[i%len(all)], nil)
			want(t, r, 200)
			if r.json(t)["state"] != "CANCELLED" {
				t.Errorf("%s", r.body)
			}
		}
		if got := ids(t, s.do(t, http.MethodGet, anyWaits+"?state=OPEN", named, nil)); len(got) != 0 {
			t.Errorf("%v", got)
		}
		s.exec(t, "delete from agent_wait")
	}
}

func TestADeskWithoutTheClaimIsRefusedWhatItWasRefused(t *testing.T) {
	const qits = lifecycletest.PlatformProjectID
	s := startAPI(t)
	bare, other := asPlatformDesk(t, s, nil), uuid.NewString()
	theirs := s.do(t, http.MethodPost, deskWaits(other), asSystem(t, s), aWait()).json(t)["id"].(string)
	for _, r := range []answer{
		s.do(t, http.MethodPost, deskWaits(other), bare, aWait()), s.do(t, http.MethodGet, deskWaits(other), bare, nil),
		s.do(t, http.MethodDelete, deskWaits(other)+"/"+theirs, bare, nil), s.do(t, http.MethodGet, anyWaits+"?desk="+other, bare, nil),
		s.do(t, http.MethodGet, deskWaits("nothing"), bare, nil),
	} {
		want(t, r, 403)
		contains(t, r.message(t), "only its own project's waits")
	}
	want(t, s.do(t, http.MethodDelete, anyWaits+"/"+theirs, bare, nil), 404)
	item := aWait()
	item["work"] = "qits-1"
	want(t, s.do(t, http.MethodPost, anyWaits, bare, item), 400)

	// A desk session as it is minted holds no desk role: no desk's waits, with the claim or without.
	for _, project := range []any{qits, nil} {
		session := s.bearer(t, "x", map[string]any{"context_kind": "desk-session", "project": project}, "qits:agent")
		r := s.do(t, http.MethodGet, anyWaits, session, nil)
		want(t, r, 403)
		contains(t, r.message(t), "roles do not allow a desk's waits")
	}
	// No desk of every project: nothing is guessed.
	for name, claims := range map[string]map[string]any{
		"no kind": {}, "another kind": {"context_kind": "workspace"}, "every project": {"context_kind": "desk-delivery", "project": "*"},
		"an empty list": {"context_kind": "desk-delivery", "project": []string{}},
		"two agents":    {"context_kind": "desk-session", "agent": "x", "agent_id": uuid.NewString()},
	} {
		if r := s.do(t, http.MethodGet, anyWaits, s.bearer(t, "x", claims, "qits:agent", "qits:desk", "qits:desk-admin"), nil); r.status != 400 {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	// Whose waits they are cannot be told from the UUID: 503, and never none. A desk that names no project needs
	// nobody to tell it.
	s.projectsDown.Store(true)
	for _, r := range []answer{s.do(t, http.MethodGet, deskWaits(qits), bare, nil), s.do(t, http.MethodGet, anyWaits, asPlatformDesk(t, s, qits), nil)} {
		want(t, r, 503)
		contains(t, r.message(t), "whose waits these are, cannot be looked up now")
	}
	want(t, s.do(t, http.MethodPost, anyWaits, bare, aWait()), 201)
	if got := ids(t, s.do(t, http.MethodGet, anyWaits, bare, nil)); len(got) != 1 {
		t.Errorf("%v", got)
	}
}

// standing inserts the ACTIVE standing agent of the project whose credential's subject is subject.
func (s *apiServer) standing(t *testing.T, subject string, slug string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := s.q.InsertStandingAgent(t.Context(), store.InsertStandingAgentParams{ID: id, RepositoryID: lifecycletest.RepoID,
		ProjectSlug: &slug, AgentName: ptr("agent-" + id.String()[:8]), Surface: ptr("project.agent"), Harness: apigen.AgentHarnessClaude.String(), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	s.exec(t, "update agent_worktree set commissioned_token_subject = $2 where id = $1", id, subject)
	return id
}

func bareAgent(t *testing.T, s *apiServer, subject string, more ...any) string {
	claims := map[string]any{"context_kind": "project-agent"}
	for i := 0; i < len(more); i += 2 {
		claims[more[i].(string)] = more[i+1]
	}
	return s.bearer(t, subject, claims, "qits:agent")
}

func TestAStandingAgentsWaitsAreTheSameWithAndWithoutTheClaim(t *testing.T) {
	const qits = lifecycletest.PlatformProjectID
	s := startAPI(t)
	me := s.standing(t, developer, "qits")
	named, bare := asProjectAgent(t, s, developer, qits), bareAgent(t, s, developer, "agent_id", me.String())
	mine := item(s, qits, "TICKET")
	foreign := waits.WorkItem{ID: uuid.NewString(), QualifiedID: "other-7", Archetype: "EPIC", ProjectID: uuid.NewString(), ProjectSlug: "other"}
	s.items.add(foreign)

	made := []string{}
	for _, c := range []struct{ door, bearer, work string }{
		{projectAgentWaits, named, mine.QualifiedID}, {anyWaits, named, mine.QualifiedID},
		{projectAgentWaits, bare, mine.QualifiedID}, {anyWaits, bare, foreign.QualifiedID}, {projectAgentWaits, bare, foreign.ID},
	} {
		r := s.do(t, http.MethodPost, c.door, c.bearer, paWait(c.work))
		want(t, r, 201)
		made = append(made, r.json(t)["id"].(string))
	}
	// Stored for the agent's project, whatever the item's is.
	var n int
	if err := s.svc.DB.QueryRow(t.Context(), "select count(*) from agent_wait where project_agent_project_id = $1 and project_slug = 'qits'", qits).Scan(&n); err != nil || n != 5 {
		t.Errorf("%d rows of the agent's project (%v)", n, err)
	}
	slices.Sort(made)
	for _, bearer := range []string{named, bare} {
		for _, door := range []string{projectAgentWaits, anyWaits} {
			if got := ids(t, s.do(t, http.MethodGet, door, bearer, nil)); !slices.Equal(got, made) {
				t.Errorf("%s: %v, want %v", door, got, made)
			}
			if got := ids(t, s.do(t, http.MethodGet, door+"?work="+foreign.QualifiedID, bearer, nil)); len(got) != 2 {
				t.Errorf("%s: %v", door, got)
			}
		}
	}
	for i, id := range made {
		want(t, s.do(t, http.MethodDelete, projectAgentWaits+"/"+id, []string{named, bare}[i%2], nil), 204)
	}
	if got := ids(t, s.do(t, http.MethodGet, projectAgentWaits, named, nil)); len(got) != 0 {
		t.Errorf("%v", got)
	}

	// An item without a wait: found for any project, and still an epic or a ticket.
	idle, task := item(s, uuid.NewString(), "TICKET"), item(s, uuid.NewString(), "TASK")
	want(t, s.do(t, http.MethodGet, projectAgentWaits+"?work="+idle.QualifiedID, bare, nil), 200)
	want(t, s.do(t, http.MethodGet, projectAgentWaits+"?work="+idle.QualifiedID, named, nil), 200)
	want(t, s.do(t, http.MethodPost, projectAgentWaits, named, paWait(idle.QualifiedID)), 201)
	want(t, s.do(t, http.MethodPost, projectAgentWaits, named, paWait(task.QualifiedID)), 400)
	want(t, s.do(t, http.MethodPost, projectAgentWaits, bare, paWait(task.QualifiedID)), 400)
	want(t, s.do(t, http.MethodPost, projectAgentWaits, bare, paWait("qits-nowhere-1")), 404)

	// Its own API, which its CLI uses, takes an item of any project too.
	own := "/workspaces/api/agents/" + me.String() + "/waits"
	r := s.do(t, http.MethodPost, own, bare, paWait(idle.QualifiedID))
	want(t, r, 201)
	if r.json(t)["work"] != idle.QualifiedID {
		t.Errorf("%s", r.body)
	}
	want(t, s.do(t, http.MethodPost, own, named, paWait(idle.QualifiedID)), 201)
}

// A wait for an item of another project wakes the agent, and its event names the agent's project.
func TestAWaitForAnotherProjectsItemWakesTheStandingAgent(t *testing.T) {
	const qits = lifecycletest.PlatformProjectID
	s := startAPI(t)
	me := s.standing(t, developer, "qits")
	foreign := item(s, uuid.NewString(), "TICKET")
	r := s.do(t, http.MethodPost, anyWaits, bareAgent(t, s, developer), map[string]any{"label": "look again", "timeout": "PT1H", "work": foreign.QualifiedID})
	want(t, r, 201)
	s.exec(t, "update agent_wait set expires_at = now() - interval '1 minute'")
	s.svc.Sweep(t.Context())
	a, err := s.q.GetAgent(t.Context(), me)
	if err != nil || a.PendingText == nil {
		t.Fatalf("not woken: %v", err)
	}
	contains(t, *a.PendingText, `(timer "look again" for `+foreign.QualifiedID+` is up)`)
	closed := slices.DeleteFunc(s.svc.Bus.(*testkit.Bus).Snapshot(), func(e eventstream.Event) bool { return e.Name != waits.NameProjectAgentWaitClosed })
	if len(closed) != 1 {
		t.Fatalf("%d closes", len(closed))
	}
	raw, _ := json.Marshal(closed[0].Payload)
	contains(t, string(raw), `"projectId":"qits"`)
	contains(t, string(raw), `"workQualifiedId":"`+foreign.QualifiedID+`"`)
}

// Which project declared a standing agent decides nothing of its waits (qits-5404): two alike but for
// project_slug get the same answers for an item of either project, and of a third.
func TestTheDeclaringProjectDecidesNothingOfAWait(t *testing.T) {
	s := startAPI(t)
	var items []waits.WorkItem
	for _, project := range []string{lifecycletest.PlatformProjectID, lifecycletest.ProjectID, uuid.NewString()} {
		items = append(items, item(s, project, "TICKET"), item(s, project, "EPIC"))
	}
	of := func(slug string) (got []int) {
		subject := "tok-project-agent-" + slug
		s.standing(t, subject, slug)
		as := bareAgent(t, s, subject)
		say := func(r answer) answer { got = append(got, r.status); return r }
		for _, i := range items {
			for _, door := range []string{anyWaits, projectAgentWaits} {
				if r := say(s.do(t, http.MethodPost, door, as, paWait(i.QualifiedID))); r.status == 201 {
					say(s.do(t, http.MethodDelete, door+"/"+r.json(t)["id"].(string), as, nil))
				}
			}
			r := say(s.do(t, http.MethodGet, projectAgentWaits+"?work="+i.QualifiedID, as, nil))
			got = append(got, len(ids(t, r)))
		}
		say(s.do(t, http.MethodGet, "/workspaces/api/desks/"+slug+"/waits", as, nil))
		return got
	}
	ours, theirs := of("qits"), of("billing")
	if !slices.Equal(ours, theirs) || !slices.Contains(ours, 201) || ours[len(ours)-1] != 403 {
		t.Errorf("declared by qits %v, by billing %v", ours, theirs)
	}
}

func TestWhoIsNoStandingAgentWithoutTheClaim(t *testing.T) {
	const qits = lifecycletest.PlatformProjectID
	s := startAPI(t)
	s.standing(t, developer, "qits")
	ticket := item(s, qits, "TICKET")
	worker := uuid.New()
	s.agent(t, worker, lifecycletest.RepoID, "tok-worker")
	refused := map[string]string{
		"no row":              bareAgent(t, s, "tok-project-agent-qits-nobody"),
		"a work agent's row":  bareAgent(t, s, "tok-worker"),
		"two agents":          bareAgent(t, s, developer, "agent", "x", "agent_id", uuid.NewString()),
		"another kind":        s.bearer(t, developer, map[string]any{"context_kind": "workspace"}, "qits:agent"),
		"no kind":             s.bearer(t, developer, nil, "qits:agent"),
		"every project":       bareAgent(t, s, developer, "project", "*"),
		"an empty list":       bareAgent(t, s, developer, "project", []string{}),
		"an admin agent's":    s.bearer(t, developer, map[string]any{"context_kind": "project-agent"}, "qits:agent", "qits:admin-agent"),
		"with the desk roles": s.bearer(t, developer, map[string]any{"context_kind": "project-agent"}, "qits:agent", "qits:desk"),
	}
	check := func(name, bearer string) {
		t.Helper()
		for _, r := range []answer{s.do(t, http.MethodPost, projectAgentWaits, bearer, paWait(ticket.QualifiedID)),
			s.do(t, http.MethodGet, projectAgentWaits, bearer, nil), s.do(t, http.MethodDelete, projectAgentWaits+"/"+uuid.NewString(), bearer, nil)} {
			if r.status != 403 || r.message(t) != "only a project's long-running agent holds these waits" {
				t.Errorf("%s: %d %s", name, r.status, r.body)
			}
		}
		if r := s.do(t, http.MethodGet, anyWaits, bearer, nil); r.status != 400 {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	for name, bearer := range refused {
		check(name, bearer)
	}
	bare := bareAgent(t, s, developer)
	// Its row names its project, with the claim too: nobody is asked.
	s.projectsDown.Store(true)
	for _, bearer := range []string{bare, asProjectAgent(t, s, developer, qits)} {
		want(t, s.do(t, http.MethodPost, projectAgentWaits, bearer, paWait(ticket.QualifiedID)), 201)
		want(t, s.do(t, http.MethodGet, projectAgentWaits, bearer, nil), 200)
		want(t, s.do(t, http.MethodDelete, projectAgentWaits+"/"+uuid.NewString(), bearer, nil), 404)
		want(t, s.do(t, http.MethodGet, anyWaits, bearer, nil), 200)
	}
	s.exec(t, "update agent_worktree set state = 'REMOVED', run_state = 'STOPPED' where kind = 'STANDING'")
	check("a removed one", bare)
}

// An ordinary agent's waits go by its credential: the project claim changes nothing.
func TestAnOrdinaryAgentsWaitsDoNotAskForTheProject(t *testing.T) {
	s := startAPI(t)
	me, other := uuid.New(), uuid.New()
	s.agent(t, me, lifecycletest.RepoID, "tok-mine")
	s.agent(t, other, lifecycletest.RepoID, "tok-other")
	as := func(project any) string {
		return s.bearer(t, "tok-mine", map[string]any{"context_kind": "workspace", "agent": me.String(), "agent_id": me.String(), "project": project}, "qits:agent")
	}
	both := []string{as(lifecycletest.ProjectID), as(nil)}
	foreign := item(s, uuid.NewString(), "TICKET")
	for i, bearer := range both {
		r := s.do(t, http.MethodPost, anyWaits, bearer, aWait())
		want(t, r, 201)
		id := r.json(t)["id"].(string)
		for _, reader := range both {
			for _, door := range []string{anyWaits, "/workspaces/api/agents/" + me.String() + "/waits"} {
				if got := ids(t, s.do(t, http.MethodGet, door+"?state=OPEN", reader, nil)); !slices.Equal(got, []string{id}) {
					t.Errorf("%v, want %s", got, id)
				}
			}
			want(t, s.do(t, http.MethodGet, "/workspaces/api/agents/"+other.String()+"/waits", reader, nil), 403)
			theirs := s.do(t, http.MethodPost, anyWaits, reader, paWait(foreign.QualifiedID))
			want(t, theirs, 201)
			want(t, s.do(t, http.MethodDelete, anyWaits+"/"+theirs.json(t)["id"].(string), reader, nil), 200)
		}
		want(t, s.do(t, http.MethodDelete, anyWaits+"/"+id, both[1-i], nil), 200)
	}
}
