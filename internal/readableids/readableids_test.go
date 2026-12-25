package readableids_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/readableids"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const project, gone = "8273c743-e0bb-4d93-90d4-391aa10d9151", "00000000-0000-4000-8000-0000000000ff"

// item is the UUID of qits-<n>.
func item(n int) string { return uuid.NewSHA1(uuid.Nil, []byte{byte(n)}).String() }

// projects is qits-projects: it knows the items in names, and the project qits.
type projects struct {
	mu    sync.Mutex
	names map[string]string
	fails map[string]bool
	down  bool
	ids   map[string]string // what is answered for the UUID, in place of the one asked for
	asked []string
	slugs []string // the projects asked for
	// answering, when set, runs before each answer.
	answering func()
}

func (p *projects) WorkItem(_ context.Context, ref string) (agents.WorkItem, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, ref)
	if p.answering != nil {
		p.answering()
	}
	if p.down || p.fails[ref] {
		return agents.WorkItem{}, false, errors.New("qits-projects did not answer")
	}
	q, ok := p.names[ref]
	if !ok {
		return agents.WorkItem{}, false, nil
	}
	if id, ok := p.ids[ref]; ok {
		return agents.WorkItem{ID: id, QualifiedID: q, ProjectSlug: "qits"}, true, nil
	}
	return agents.WorkItem{ID: ref, QualifiedID: q, ProjectID: project}, true, nil
}

func (p *projects) ProjectSlug(_ context.Context, id string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.slugs = append(p.slugs, id)
	if p.down || p.fails[id] {
		return "", errors.New("qits-projects did not answer")
	}
	if id == project {
		return "qits", nil
	}
	return "", nil
}

type env struct {
	*testing.T
	db    *db.Pool
	q     *store.Queries
	p     *projects
	log   bytes.Buffer
	clock time.Time
}

func newEnv(t *testing.T) *env {
	pool := testkit.Database(t)
	return &env{T: t, db: pool, q: store.New(pool), clock: time.Now(), p: &projects{names: map[string]string{}, fails: map[string]bool{}}}
}

// filler is a replica that just started.
func (e *env) filler() *readableids.Filler {
	return &readableids.Filler{DB: e.db, Projects: e.p, Log: slog.New(slog.NewTextHandler(&e.log, nil)), Now: func() time.Time { return e.clock }}
}

func (e *env) pass(f *readableids.Filler) bool {
	e.Helper()
	more, err := f.Pass(e.Context())
	if err != nil {
		e.Fatal(err)
	}
	return more
}

func (e *env) exec(sql string, args ...any) {
	e.Helper()
	if _, err := e.db.Exec(e.Context(), sql, args...); err != nil {
		e.Fatal(err)
	}
}

// agent inserts a WORK agent as the version before the columns does.
func (e *env) agent(work, state string) uuid.UUID {
	e.Helper()
	id := uuid.New()
	e.exec(`insert into agent_worktree (id, repository_id, work_id, wrapper_branch, state, created_at) values ($1, 'r', $2, 'b', $3, now())`, id, work, state)
	return id
}

func (e *env) session(work, state string) uuid.UUID {
	e.Helper()
	id := uuid.New()
	e.exec(`insert into agent_worktree (id, repository_id, kind, project_id, project_slug, agent_name, surface, token_kind, token_context, token_entity, state, created_at)
		values ($1, 'r', 'PROJECT', $2, 'qits', $3, 's', 'refinement', '7', $4, $5, now())`, id, project, "room-"+id.String(), work, state)
	return id
}

func (e *env) wait(desk, projectAgent, state string) uuid.UUID {
	e.Helper()
	id := uuid.New()
	if desk != "" {
		e.exec(`insert into agent_wait (id, desk_project_id, label, state, created_at, closed_at) values ($1, $2, 'w', $3::text, now(), case when $3::text <> 'OPEN' then now() end)`,
			id, desk, state)
	} else {
		e.exec(`insert into agent_wait (id, project_agent_subject, project_agent_project_id, work_id, work_qualified_id, label, state, created_at, closed_at)
			values ($1, 'tok', $2, $3, 'qits-1', 'w', $4::text, now(), case when $4::text <> 'OPEN' then now() end)`, id, projectAgent, item(1), state)
	}
	return id
}

// want compares a column of a row, "" for null.
func (e *env) want(table, column string, id uuid.UUID, want string) {
	e.Helper()
	var got string
	if err := e.db.QueryRow(e.Context(), "select coalesce("+column+"::text, '') from "+table+" where id = $1", id).Scan(&got); err != nil {
		e.Fatal(err)
	}
	if got != want {
		e.Errorf("%s.%s is %q, want %q", table, column, got, want)
	}
}

// count is Count by row: missing and, of these, unknown.
func (e *env) count(f *readableids.Filler) map[string][2]int64 {
	e.Helper()
	rows, err := f.Count(e.Context())
	if err != nil {
		e.Fatal(err)
	}
	out := map[string][2]int64{}
	for _, r := range rows {
		if r.Missing > 0 {
			out[r.What] = [2]int64{r.Missing, r.Unknown}
		}
	}
	return out
}

// Rows of every kind get their readable ids, each id is asked for once, and one qits-projects does not
// know is marked, logged once and never asked for again, not by a new process either.
func TestOldRowsOfEveryKindAreFilled(t *testing.T) {
	e := newEnv(t)
	e.p.names[item(1)], e.p.names[item(2)] = "qits-1", "qits-2"
	active, removed := e.agent(item(1), apigen.AgentStateActive.String()), e.agent(item(1), apigen.AgentStateRemoved.String())
	lost, session, ended := e.agent(item(9), apigen.AgentStateObsolete.String()), e.session(item(2), apigen.AgentStateActive.String()), e.session(item(3), apigen.AgentStateRemoved.String())
	desk, held, closed := e.wait(project, "", "OPEN"), e.wait("", project, "OPEN"), e.wait("", project, "MATCHED")
	strange := e.wait(gone, "", "OPEN")
	own := uuid.New()
	e.exec(`insert into agent_wait (id, agent_id, label, created_at, subject_kind, subject_ref) values ($1, $2, 'w', now(), 'WORK_ITEM', $3)`, own, active, item(1))
	e.exec(`insert into standing_agent_claim (id, agent_id, entity_id, qualified_id, archetype) values ($1, $2, $3, 'qits-1', 'TICKET'), ($4, $2, $5, $5, 'TICKET')`,
		uuid.New(), session, item(1), uuid.New(), item(2))

	f := e.filler()
	want := map[string][2]int64{"agent_repository": {3, 0}, "agent_item": {2, 0}, "refinement_item": {1, 0}, "claim_item": {1, 0}, "wait_project": {3, 0}, "wait_subject": {1, 0}}
	got := e.count(f)
	for what, n := range want {
		if got[what] != n || len(got) != len(want) {
			t.Errorf("before: %v, want %v", got, want)
			break
		}
	}
	if e.pass(f) {
		t.Error("more to do after one batch")
	}
	for _, id := range []uuid.UUID{active, removed} {
		e.want("agent_worktree", "work_qualified_id", id, "qits-1")
	}
	e.want("agent_worktree", "work_qualified_id", lost, "")
	e.want("agent_worktree", "readable_id_unknown_at is not null", lost, "true")
	e.want("agent_worktree", "token_entity_qualified_id", session, "qits-2")
	e.want("agent_worktree", "token_entity_qualified_id", ended, "")
	for _, id := range []uuid.UUID{desk, held, closed} {
		e.want("agent_wait", "project_slug", id, "qits")
	}
	e.want("agent_wait", "project_slug", strange, "")
	e.want("agent_wait", "project_slug", own, "")
	if got := e.count(f); got["agent_item"] != [2]int64{1, 1} || got["wait_project"] != [2]int64{1, 1} || got["refinement_item"] != [2]int64{} {
		t.Errorf("after: %v", got)
	}

	e.pass(f)
	e.pass(e.filler())
	if len(e.p.asked) != 3 || len(e.p.slugs) != 2 {
		t.Errorf("asked for %v and the projects %v; want three items and two projects", e.p.asked, e.p.slugs)
	}
	if n := strings.Count(e.log.String(), "does not know"); n != 1 {
		t.Errorf("the unknown item was logged %d times:\n%s", n, &e.log)
	}
}

// An answer need not say the UUID; one that says another is another item's.
func TestAnAnswerWithoutTheUUIDFillsARow(t *testing.T) {
	e := newEnv(t)
	unsaid, other := e.agent(item(1), "ACTIVE"), e.agent(item(2), "ACTIVE")
	e.p.names[item(1)], e.p.names[item(2)] = "qits-1", "qits-2"
	e.p.ids = map[string]string{item(1): "", item(2): item(3)}
	e.pass(e.filler())
	e.want("agent_worktree", "work_qualified_id", unsaid, "qits-1")
	e.want("agent_worktree", "work_qualified_id", other, "")
}

// Living agents come first, a batch is bounded, and a process that starts half way goes on with the rest.
func TestTheFillGoesOnAfterARestart(t *testing.T) {
	e := newEnv(t)
	for n := range 50 {
		e.p.names[item(n)] = "qits-1"
		e.agent(item(n), apigen.AgentStateRemoved.String())
	}
	e.p.names[item(100)] = "qits-100"
	e.exec("update agent_worktree set created_at = now() + interval '1 hour'")
	living := e.agent(item(100), apigen.AgentStateActive.String())
	if !e.pass(e.filler()) || len(e.p.asked) != 20 || e.p.asked[0] != item(100) {
		t.Fatalf("the first batch asked %d, first %v", len(e.p.asked), e.p.asked)
	}
	e.want("agent_worktree", "work_qualified_id", living, "qits-100")
	f := e.filler()
	if !e.pass(f) || e.pass(f) {
		t.Error("two more batches were not enough, or one was")
	}
	if len(e.p.asked) != 51 {
		t.Errorf("asked %d times for 51 items", len(e.p.asked))
	}
}

// While qits-projects is away nothing is marked, it is asked little, and that is logged once; back, the
// rows are filled. An item that only fails itself does not stand before the others.
func TestQitsProjectsAwayAndBack(t *testing.T) {
	e := newEnv(t)
	e.p.down = true
	var rows []uuid.UUID
	for n := range 10 {
		e.p.names[item(n)] = "qits-" + strconv.Itoa(n+1)
		rows = append(rows, e.agent(item(n), apigen.AgentStateActive.String()))
	}
	desk := e.wait(project, "", "OPEN")
	f := e.filler()
	for range 5 {
		if e.pass(f) {
			t.Error("more to do now, with qits-projects away")
		}
		e.clock = e.clock.Add(time.Minute)
	}
	if n := strings.Count(e.log.String(), "\n"); n != 1 || len(e.p.asked) > 15 {
		t.Errorf("%d questions, and logged:\n%s", len(e.p.asked), &e.log)
	}
	if got := e.count(f); got["agent_item"] != [2]int64{10, 0} || got["wait_project"] != [2]int64{1, 0} {
		t.Errorf("away: %v", got)
	}
	other := e.wait(gone, "", "OPEN")
	e.p.down, e.p.fails[item(0)], e.p.fails[gone] = false, true, true
	for range 7 {
		e.clock = e.clock.Add(time.Minute)
		e.pass(f)
	}
	for n, id := range rows[1:] {
		e.want("agent_worktree", "work_qualified_id", id, "qits-"+strconv.Itoa(n+2))
	}
	e.want("agent_worktree", "work_qualified_id", rows[0], "")
	e.want("agent_wait", "project_slug", desk, "qits")
	e.want("agent_wait", "project_unknown_at is not null", other, "false") // not told is not unknown
	if n := strings.Count(e.log.String(), "level=WARN"); n > 1 || !strings.Contains(e.log.String(), "again") {
		t.Errorf("logged:\n%s", &e.log)
	}
	delete(e.p.fails, item(0))
	e.clock = e.clock.Add(10 * time.Minute)
	e.pass(f)
	e.want("agent_worktree", "work_qualified_id", rows[0], "qits-1")
}

// Of two replicas one fills and the other does nothing meanwhile.
func TestOneReplicaFills(t *testing.T) {
	e := newEnv(t)
	e.p.names[item(1)] = "qits-1"
	id := e.agent(item(1), apigen.AgentStateActive.String())
	other := &readableids.Filler{DB: e.db, Projects: &projects{down: true}, Log: slog.New(slog.DiscardHandler)}
	asked := other.Projects.(*projects)
	e.p.answering = func() {
		if more, err := other.Pass(context.Background()); more || err != nil {
			t.Errorf("the other replica: %v %v", more, err)
		}
	}
	e.pass(e.filler())
	if len(asked.asked) != 0 {
		t.Errorf("the other replica asked %v", asked.asked)
	}
	e.want("agent_worktree", "work_qualified_id", id, "qits-1")
	e.pass(other) // the lock is free again, and nothing is left
	if len(asked.asked) != 0 {
		t.Errorf("asked again: %v", asked.asked)
	}
}

// A row somebody holds is passed over, not waited for, and filled later from the kept answer.
func TestABusyRowIsNotWaitedFor(t *testing.T) {
	e := newEnv(t)
	e.p.names[item(1)] = "qits-1"
	id := e.agent(item(1), apigen.AgentStateActive.String())
	tx, err := e.db.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.New(tx).LockAgent(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	f := e.filler()
	e.pass(f)
	e.want("agent_worktree", "work_qualified_id", id, "")
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.pass(f)
	e.want("agent_worktree", "work_qualified_id", id, "qits-1")
	if len(e.p.asked) != 1 {
		t.Errorf("asked %d times", len(e.p.asked))
	}
}

// A qualified id another ACTIVE agent has is not written twice: that row stays as it is, is told of once,
// and the others are filled.
func TestAQualifiedIDTwiceStopsNoOther(t *testing.T) {
	e := newEnv(t)
	e.p.names[item(1)], e.p.names[item(2)], e.p.names[item(3)] = "qits-1", "qits-1", "qits-3"
	first := e.agent(item(1), apigen.AgentStateActive.String())
	f := e.filler()
	e.pass(f)
	twin, other := e.agent(item(2), apigen.AgentStateActive.String()), e.agent(item(3), apigen.AgentStateActive.String())
	for range 8 {
		e.pass(f)
		e.clock = e.clock.Add(time.Minute)
	}
	e.want("agent_worktree", "work_qualified_id", first, "qits-1")
	e.want("agent_worktree", "work_qualified_id", twin, "")
	e.want("agent_worktree", "work_qualified_id", other, "qits-3")
	if n := strings.Count(e.log.String(), "level=WARN"); n != 1 {
		t.Errorf("logged:\n%s", &e.log)
	}
}
