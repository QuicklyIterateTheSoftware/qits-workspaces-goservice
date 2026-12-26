package waits_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

const anyWaits = "/workspaces/api/waits"

// Every caller may do on /waits exactly what it may do on the holder's own
// API: the same status for each verb, holder and caller.
func TestACallerMayDoOnWaitsOnlyWhatTheHoldersOwnAPIAllows(t *testing.T) {
	s := startAPI(t)
	agent, foreign, adhoc := uuid.New(), uuid.New(), s.adhocAgent(t)
	const mine = "tok-workspace-agent-mine"
	s.agent(t, agent, lifecycletest.RepoID, mine)
	s.agent(t, foreign, "another-repository", "tok-workspace-agent-foreign")
	project, other, qits := lifecycletest.ProjectID, uuid.NewString(), lifecycletest.PlatformProjectID
	in := func(project string, more ...string) map[string]any {
		claims := map[string]any{"project": project}
		for i := 0; i < len(more); i += 2 {
			claims[more[i]] = more[i+1]
		}
		return claims
	}
	callers := map[string]string{
		"nobody":                               "",
		"a person":                             s.bearer(t, "jan", nil, "qits:admin"),
		"the ad-hoc agent's leader":            s.bearer(t, "alice", nil, "qits:admin"),
		"the ad-hoc agent":                     s.bearer(t, "tok-fox", in(project, "agent", adhoc.String()), "qits:agent"),
		"the platform":                         s.bearer(t, "qits-projects", nil, "qits:system"),
		"the agent":                            s.bearer(t, mine, in(project, "agent", agent.String()), "qits:agent"),
		"the agent, with no claim":             s.bearer(t, mine, nil, "qits:agent"),
		"another agent of the project":         s.bearer(t, "tok-workspace-agent-other", in(project, "agent", uuid.NewString()), "qits:agent"),
		"one that claims to be the agent":      s.bearer(t, "tok-workspace-agent-other", in(project, "agent", agent.String()), "qits:agent"),
		"an admin agent":                       s.bearer(t, "admin-agent", in(project), "qits:admin-agent", "qits:agent"),
		"the desk":                             s.bearer(t, "desk", in(project, "context_kind", "desk-session"), "qits:desk-admin", "qits:agent"),
		"a desk session without the desk role": s.bearer(t, "desk", in(project, "context_kind", "desk-session"), "qits:agent"),
		"another project's desk":               s.bearer(t, "desk", in(other, "context_kind", "desk-session"), "qits:desk-admin", "qits:agent"),
		"a desk of every project":              s.bearer(t, "desk", in("*"), "qits:desk-admin"),
		"a desk of no project":                 s.bearer(t, "desk", nil, "qits:desk-admin"),
		"the plain desk role":                  s.bearer(t, "desk", in(project), "qits:desk"),
		"the project's long-running agent":     s.bearer(t, developer, in(project, "context_kind", "project-agent"), "qits:agent"),
		"a project agent without the role":     s.bearer(t, developer, in(project, "context_kind", "project-agent"), "qits:admin-agent"),
		"another project's long-running agent": s.bearer(t, developer, in(other, "context_kind", "project-agent"), "qits:agent"),
		"a caller with no role":                s.bearer(t, "x", in(project)),
		"the platform's desk without a claim":  asPlatformDesk(t, s, nil),
		"a desk session without a claim":       s.bearer(t, "desk", map[string]any{"context_kind": "desk-session"}, "qits:desk-admin", "qits:agent"),
		"a standing agent without a claim":     s.bearer(t, developer, map[string]any{"context_kind": "project-agent"}, "qits:agent"),
	}
	allowed := 0
	for holder, h := range map[string]struct{ own, key, id string }{
		"the agent":         {"/workspaces/api/agents/" + agent.String() + "/waits", "agent", agent.String()},
		"a foreign agent":   {"/workspaces/api/agents/" + foreign.String() + "/waits", "agent", foreign.String()},
		"an ad-hoc agent":   {"/workspaces/api/agents/" + adhoc.String() + "/waits", "agent", adhoc.String()},
		"an unknown agent":  {"/workspaces/api/agents/" + developerWork + "/waits", "agent", developerWork},
		"no agent's id":     {"/workspaces/api/agents/nobody/waits", "agent", "nobody"},
		"the desk":          {deskWaits(project), "desk", project},
		"no project's id":   {deskWaits("nothing"), "desk", "nothing"},
		"another project's": {deskWaits(other), "desk", other},
		"the platform's":    {deskWaits(qits), "desk", qits},
	} {
		for caller, bearer := range callers {
			t.Run(caller+" for "+holder, func(t *testing.T) {
				named := "?" + url.Values{h.key: {h.id}}.Encode()
				same := func(verb string, own, any answer) {
					t.Helper()
					if own.status != any.status {
						t.Errorf("%s: %d on its own API, %d on /waits: %s", verb, own.status, any.status, any.body)
					}
					if own.status < 300 {
						allowed++
					}
				}
				body := aWait()
				body[h.key] = h.id
				declared := s.do(t, http.MethodPost, h.own, bearer, aWait())
				same("declare", declared, s.do(t, http.MethodPost, anyWaits, bearer, body))
				same("list", s.do(t, http.MethodGet, h.own, bearer, nil), s.do(t, http.MethodGet, anyWaits+named, bearer, nil))
				wait := "/" + uuid.NewString()
				if h.id == project || h.id == other || h.id == qits || h.id == agent.String() || h.id == foreign.String() || h.id == adhoc.String() {
					made := s.do(t, http.MethodPost, h.own, callers["the platform"], aWait())
					want(t, made, 201)
					wait = "/" + made.json(t)["id"].(string)
				}
				// A refused cancel first: it must leave the wait as it is.
				any := s.do(t, http.MethodDelete, anyWaits+wait+named, bearer, nil)
				same("cancel", s.do(t, http.MethodDelete, h.own+wait, bearer, nil), any)
				s.exec(t, "delete from agent_wait")
			})
		}
	}
	if allowed < 30 {
		t.Errorf("only %d calls were allowed", allowed)
	}
}

const developerWork = "01a250f3-0000-7000-8000-0000000000aa"

// With no holder named the caller's token names it, and nobody else's waits are reached.
func TestTheHolderComesFromTheToken(t *testing.T) {
	s := startAPI(t)
	agent := uuid.New()
	const subject = "tok-workspace-agent-mine"
	s.agent(t, agent, lifecycletest.RepoID, subject)
	project := lifecycletest.ProjectID
	ticket := item(s, project, "TICKET")
	platform := asSystem(t, s)
	for name, c := range map[string]struct {
		bearer string
		body   map[string]any
		holds  func(map[string]any) bool
		own    string
	}{
		"an agent": {s.bearer(t, subject, map[string]any{"agent": agent.String(), "project": project}, "qits:agent"), aWait(),
			func(w map[string]any) bool { return w["agentId"] == agent.String() }, "/workspaces/api/agents/" + agent.String() + "/waits"},
		"a desk session": {s.bearer(t, "desk", map[string]any{"project": project, "context_kind": "desk-session"}, "qits:desk-admin"), aWait(),
			func(w map[string]any) bool { return w["agentId"] == nil }, deskWaits(project)},
		"a delivery desk": {s.bearer(t, "desk", map[string]any{"project": project, "context_kind": "desk-delivery"}, "qits:desk-admin"), aWait(),
			func(w map[string]any) bool { return w["agentId"] == nil }, deskWaits(project)},
		"a project's agent": {asProjectAgent(t, s, developer, project), paWait(ticket.QualifiedID),
			func(w map[string]any) bool { return w["work"] == ticket.QualifiedID }, projectAgentWaits},
	} {
		t.Run(name, func(t *testing.T) {
			r := s.do(t, http.MethodPost, anyWaits, c.bearer, c.body)
			want(t, r, 201)
			made := r.json(t)
			if !c.holds(made) || !strings.HasPrefix(made["note"].(string), "Declared. End your turn now: you get a new turn when it fires") {
				t.Fatalf("%s", r.body)
			}
			// Its own API shows the same wait.
			if own := s.do(t, http.MethodGet, c.own, c.bearer, nil); len(own.waits(t)) != 1 {
				t.Errorf("%s", own.body)
			}
			for query, n := range map[string]int{"": 1, "?state=open": 1, "?state=CANCELLED": 0} {
				if l := s.do(t, http.MethodGet, anyWaits+query, c.bearer, nil); len(l.waits(t)) != n {
					t.Errorf("%s: %s", query, l.body)
				}
			}
			// Another holder's wait is none of its own.
			for _, foreign := range []string{"/workspaces/api/agents/" + agent.String() + "/waits", deskWaits(project)} {
				if foreign == c.own {
					continue
				}
				theirs := s.do(t, http.MethodPost, foreign, platform, aWait()).json(t)["id"].(string)
				want(t, s.do(t, http.MethodDelete, anyWaits+"/"+theirs, c.bearer, nil), 404)
			}
			r = s.do(t, http.MethodDelete, anyWaits+"/"+made["id"].(string), c.bearer, nil)
			want(t, r, 200)
			if got := r.json(t); got["state"] != "CANCELLED" || !c.holds(got) {
				t.Errorf("%s", r.body)
			}
			want(t, s.do(t, http.MethodDelete, anyWaits+"/x", c.bearer, nil), 404)
			want(t, s.do(t, http.MethodGet, anyWaits+"?state=odd", c.bearer, nil), 400)
			s.exec(t, "delete from agent_wait")
		})
	}
	for _, bearer := range []string{s.bearer(t, "jan", nil, "qits:admin"), platform, s.bearer(t, "x", map[string]any{"project": project}, "qits:agent"),
		s.bearer(t, "x", map[string]any{"project": project, "context_kind": "workspace"}, "qits:agent")} {
		for _, r := range []answer{s.do(t, http.MethodPost, anyWaits, bearer, aWait()), s.do(t, http.MethodGet, anyWaits, bearer, nil),
			s.do(t, http.MethodDelete, anyWaits+"/"+uuid.NewString(), bearer, nil)} {
			want(t, r, 400)
			contains(t, r.message(t), "No holder")
		}
	}
	both := map[string]any{"agent": agent.String(), "desk": project}
	want(t, s.do(t, http.MethodPost, anyWaits, platform, both), 400)
	want(t, s.do(t, http.MethodGet, anyWaits+"?agent="+agent.String()+"&desk="+project, platform, nil), 400)
}

func TestAProjectAgentsWaitsNarrowToAnItemAndAState(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	one, two := item(s, project, "TICKET"), item(s, project, "EPIC")
	me := asProjectAgent(t, s, developer, project)
	for _, w := range []waits.WorkItem{one, one, two} {
		want(t, s.do(t, http.MethodPost, anyWaits, me, paWait(w.QualifiedID)), 201)
	}
	closed := s.do(t, http.MethodGet, anyWaits, me, nil).waits(t)[0].(map[string]any)["id"].(string) // of two
	want(t, s.do(t, http.MethodDelete, anyWaits+"/"+closed, me, nil), 200)
	for query, n := range map[string]int{"": 3, "?state=OPEN": 2, "?state=cancelled": 1, "?work=" + one.QualifiedID: 2, "?work=" + one.ID: 2,
		"?work=" + two.QualifiedID + "&state=OPEN": 0} {
		if l := s.do(t, http.MethodGet, anyWaits+query, me, nil); len(l.waits(t)) != n {
			t.Errorf("%s: want %d: %s", query, n, l.body)
		}
	}
	want(t, s.do(t, http.MethodGet, anyWaits+"?work=qits-999999", me, nil), 404)
}

func TestAWaitForAWorkItemToReachAStatus(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	ticket, issue := item(s, project, "TICKET"), item(s, project, "ISSUE")
	odd := item(s, project, "NOTE")
	platform, me := asSystem(t, s), asProjectAgent(t, s, developer, project)
	r := s.do(t, http.MethodPost, anyWaits, platform, map[string]any{"desk": project, "workItem": issue.QualifiedID,
		"statuses": []string{"resolved", " OBSOLETE", "RESOLVED"}, "timeout": "1h30m"})
	want(t, r, 201)
	if got := conditions(t, r); len(got) != 2 || got[0] != "entities[].entityId="+issue.ID+" entities[].status=RESOLVED" ||
		got[1] != "entities[].entityId="+issue.ID+" entities[].status=OBSOLETE" {
		t.Errorf("%v", got)
	}
	if r.json(t)["label"] != issue.QualifiedID+" to reach RESOLVED or OBSOLETE" {
		t.Errorf("%s", r.body)
	}
	// A project agent's wait is held for the item it is on.
	r = s.do(t, http.MethodPost, anyWaits, me, map[string]any{"workItem": ticket.QualifiedID, "statuses": []string{"DONE"}, "label": "mine"})
	want(t, r, 201)
	if b := r.json(t); b["work"] != ticket.QualifiedID || b["label"] != "mine" {
		t.Errorf("%s", r.body)
	}
	many := strings.Split(strings.Repeat("a,", 17), ",")
	for i := range many {
		many[i] += strings.Repeat("x", i)
	}
	for _, c := range []struct {
		body   map[string]any
		status int
		says   string
	}{
		{map[string]any{"workItem": ticket.QualifiedID, "statuses": []string{"RESOLVED"}}, 400, "which has no status RESOLVED: a wait for it could never fire. Its statuses are REPORTED, VERIFIED, DONE, DROPPED."},
		{map[string]any{"workItem": odd.QualifiedID, "statuses": []string{"DONE"}}, 400, "has no lifecycle"},
		{map[string]any{"workItem": "qits-999999", "statuses": []string{"DONE"}}, 404, "Work item not found: qits-999999"},
		{map[string]any{"workItem": ticket.QualifiedID}, 400, "Name the `statuses`"},
		{map[string]any{"workItem": ticket.QualifiedID, "statuses": many}, 400, "the most is 16"},
		{map[string]any{"workItem": " ", "statuses": []string{"DONE"}}, 400, "Name the work item"},
		{map[string]any{"statuses": []string{"DONE"}, "branch": "ticket/qits-1"}, 400, "name its `workItem`"},
		{map[string]any{"workItem": ticket.QualifiedID, "statuses": []string{"DONE"}, "branch": "ticket/qits-1"}, 400, "A wait is on one thing"},
		{map[string]any{"timeout": "2 hours"}, 400, "nor a short one such as 2h"},
		{map[string]any{"timeout": "25h"}, 400, "at most PT24H"},
		{map[string]any{"timeout": "0m"}, 400, "must be positive"},
	} {
		c.body["desk"] = project
		r := s.do(t, http.MethodPost, anyWaits, platform, c.body)
		want(t, r, c.status)
		contains(t, r.message(t), c.says)
	}
	want(t, s.do(t, http.MethodPost, anyWaits, me, map[string]any{"branch": "main", "until": "live"}), 400)
}

type subjects map[string]waits.Resolved

func (f subjects) ResolveBranch(ctx context.Context, branch, _ string) (*waits.Resolved, error) {
	return f.Resolve(ctx, "", branch)
}

func (f subjects) Resolve(_ context.Context, _, ref string) (*waits.Resolved, error) {
	found, ok := f[ref]
	if !ok {
		return nil, waits.NotFound("No release request " + ref + ".")
	}
	return &found, nil
}

// The note says where the subject stands; a wait that is broken at once is refused.
func TestWhereThePresetsSubjectStands(t *testing.T) {
	s := startAPI(t)
	delivered := func(step string) waits.Resolved {
		return waits.Resolved{Branch: &waits.Branch{Everywhere: step, Deliveries: []waits.Delivery{{Repository: "r", Step: step}}}}
	}
	s.svc.Resolver = subjects{"a-rr-1": {State: "PENDING"}, "a-rr-2": {State: "FINALIZED"}, "a-rr-3": {State: "REJECTED"},
		"ticket/qits-1": delivered("JOINED"), "ticket/qits-2": delivered("LIVE")}
	project := uuid.NewString()
	desk := s.bearer(t, "desk", map[string]any{"project": project, "context_kind": "desk-session"}, "qits:desk-admin")
	const everyProject = "\nNo project is named, so every project counts."
	const waiting, done = "\nDeclared. End your turn now: you get a new turn when it fires or times out. Do not poll.",
		"\nMatched already when declared: carry on, there is nothing to wait for."
	for _, c := range []struct {
		body map[string]any
		note string
	}{
		{map[string]any{"releaseRequest": "a-rr-1"}, "a-rr-1 is PENDING now; waiting for its outcome." + waiting},
		{map[string]any{"releaseRequest": "a-rr-2"}, "a-rr-2 is already FINALIZED." + done},
		{map[string]any{"releaseRequest": "a-rr-3"}, "a-rr-3 is REJECTED now; waiting for its next outcome." + waiting},
		{map[string]any{"branch": "ticket/qits-1", "until": "LIVE", "repository": "r"}, "branch ticket/qits-1 in r is JOINED now; waiting until live." + everyProject + waiting},
		{map[string]any{"branch": "ticket/qits-1", "repository": "r", "project": "qits"}, "branch ticket/qits-1 in r of project qits is JOINED now; waiting until live." + waiting},
		{map[string]any{"branch": "ticket/qits-1", "project": "qits"}, "branch ticket/qits-1 of project qits is JOINED now; waiting until live." + waiting},
		{map[string]any{"branch": "ticket/qits-1"}, "branch ticket/qits-1 is JOINED now; waiting until live." + everyProject + waiting},
		{map[string]any{"branch": "ticket/qits-2", "until": "released"}, "branch ticket/qits-2 is already LIVE." + everyProject + done},
		{map[string]any{"timeout": "1h"}, "Declared. End your turn now: you get a new turn when the time comes. Do not poll."},
	} {
		r := s.do(t, http.MethodPost, anyWaits, desk, c.body)
		want(t, r, 201)
		if got := r.json(t)["note"]; got != c.note {
			t.Errorf("%v\n%q\nwant\n%q", c.body, got, c.note)
		}
	}
	r := s.do(t, http.MethodPost, anyWaits, desk, map[string]any{"releaseRequest": "a-rr-9"})
	want(t, r, 409)
	if r.json(t)["code"] != "WAIT_BROKEN" || !strings.HasPrefix(r.message(t), "The wait was declared but is already BROKEN: ") {
		t.Errorf("%s", r.body)
	}
	if l := s.do(t, http.MethodGet, anyWaits+"?state=BROKEN", desk, nil); len(l.waits(t)) != 1 {
		t.Errorf("%s", l.body)
	}
}

// A branch wait names the project it was given in its conditions and its label; the APIs older than /waits
// leave the field alone.
func TestABranchWaitTakesAProject(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	platform := asSystem(t, s)
	r := s.do(t, http.MethodPost, anyWaits, platform, map[string]any{"desk": project, "branch": "ticket/qits-1", "repository": "r", "project": " qits "})
	want(t, r, 201)
	for _, g := range conditions(t, r) {
		if !strings.HasPrefix(g, "branch=ticket/qits-1 repository=r projectSlug=qits step=") {
			t.Error(g)
		}
	}
	if l := r.json(t)["label"]; l != "branch ticket/qits-1 live in r (project qits)" {
		t.Error(l)
	}
	r = s.do(t, http.MethodPost, anyWaits, platform, map[string]any{"desk": project, "branch": "ticket/qits-1", "project": "qits"})
	want(t, r, 201)
	if got := conditions(t, r); len(got) != 4 || got[0] != "branch=ticket/qits-1 projectSlug=qits everywhere=LIVE" {
		t.Error(got)
	}
	r = s.do(t, http.MethodPost, anyWaits, platform, map[string]any{"desk": project, "releaseRequest": "a-rr-1", "project": "qits"})
	want(t, r, 400)
	contains(t, r.message(t), "`project` belongs to a branch wait")
	older := map[string]any{"branch": "ticket/qits-1", "project": "qits"}
	for path, bearer := range map[string]string{deskWaits(project): platform, projectAgentWaits: asProjectAgent(t, s, developer, project)} {
		if path == projectAgentWaits {
			older["work"] = item(s, project, "TICKET").QualifiedID
		} else {
			delete(older, "work")
		}
		r = s.do(t, http.MethodPost, path, bearer, older)
		want(t, r, 201)
		if got := conditions(t, r)[0]; strings.Contains(got, "projectSlug") {
			t.Errorf("%s: %s", path, got)
		}
	}
}

func TestTheRegistryOfArchetypes(t *testing.T) {
	status, body := 200, `{"archetypes":[{"archetype":"ISSUE","lifecycle":["OPEN","RESOLVED"]},{"archetype":"X"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	c := &waits.ProjectsClient{URL: srv.URL}
	if got, err := c.Lifecycles(context.Background()); err != nil || len(got["ISSUE"]) != 2 || len(got["X"]) != 0 {
		t.Error(got, err)
	}
	body = "<html>"
	if _, err := c.Lifecycles(context.Background()); err == nil {
		t.Error("no JSON is taken")
	}
	status = 503
	if _, err := c.Lifecycles(context.Background()); err == nil {
		t.Error("a 503 is taken")
	}
	srv.Close()
	if _, err := c.Lifecycles(context.Background()); err == nil {
		t.Error("no answer is taken")
	}
}
