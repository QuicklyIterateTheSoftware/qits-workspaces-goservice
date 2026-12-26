package store_test

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
	"qits.wohlben.eu/qits-workspaces-goservice/migrations"
)

const (
	itemOne   = "01a250f3-0000-7000-8000-000000000001" // qits-1
	itemTwo   = "01a250f3-0000-7000-8000-000000000002" // qits-2
	itemThree = "01a250f3-0000-7000-8000-000000000003" // ledger-1: the number of qits-1 in another project
)

// Every query on the agents of an item finds a row by its qualified id, and one that lacks it by the
// item's UUID, ACTIVE or REMOVED; never another item's (qits-4935).
func TestAnItemsAgentsAreFoundByItsQualifiedID(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	slot, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "wrapper"})
	must(t, "slot", err)
	names := map[uuid.UUID]string{}
	agent := func(name, work, qualified, state string, minute int) {
		a := newAgent(t, q, work, minute)
		names[a.ID] = name
		_, err := pool.Exec(ctx, `update agent_worktree set state = $2, work_qualified_id = nullif($3, ''), entity_id = null, workspace_id = $4 where id = $1`,
			a.ID, state, qualified, slot.ID)
		must(t, "set", err)
	}
	agent("one removed, filled", itemOne, "qits-1", apigen.AgentStateRemoved.String(), 1)
	agent("one removed", itemOne, "", apigen.AgentStateRemoved.String(), 2)
	agent("one", itemOne, "qits-1", apigen.AgentStateActive.String(), 3)
	agent("two removed", itemTwo, "", apigen.AgentStateRemoved.String(), 4)
	agent("two", itemTwo, "", apigen.AgentStateActive.String(), 5)
	agent("three", itemThree, "ledger-1", apigen.AgentStateActive.String(), 6)

	for _, c := range []struct {
		ref           workids.Ref
		active        string
		removed, refs []string
	}{
		{workids.RefOf(itemOne, "qits-1"), "one", []string{"one removed", "one removed, filled"}, []string{"one", "one removed", "one removed, filled"}},
		{workids.RefOf(itemOne, ""), "one", []string{"one removed", "one removed, filled"}, []string{"one", "one removed", "one removed, filled"}},
		{workids.RefOf(" QITS-1 ", ""), "one", []string{"one removed, filled"}, []string{"one", "one removed, filled"}},
		{workids.RefOf(itemTwo, "qits-2"), "two", []string{"two removed"}, []string{"two", "two removed"}},
		{workids.RefOf(itemTwo, ""), "two", []string{"two removed"}, []string{"two", "two removed"}},
		{workids.RefOf("ledger-1", ""), "three", nil, []string{"three"}},
		{workids.RefOf("other-1", ""), "", nil, nil},
		{workids.RefOf("qits-2", ""), "", nil, nil}, // the row lacks it: AreReadableIDsMissing says to ask for the UUID
		// A filled row is the item's it says, whatever UUID comes with another qualified id.
		{workids.RefOf(itemThree, "qits-9"), "", nil, nil},
		{workids.Ref{}, "", nil, nil},
	} {
		list := func(rows []store.AgentWorktree, err error) (out []string) {
			t.Helper()
			must(t, "list", err)
			for _, a := range rows {
				out = append(out, names[a.ID])
			}
			return out
		}
		same := func(what string, got, want []string) {
			t.Helper()
			if !slices.Equal(got, want) {
				t.Errorf("%+v: %s %q, want %q", c.ref, what, got, want)
			}
		}
		var active []string
		if c.active != "" {
			active = []string{c.active}
		}
		a, err := q.FindActiveAgentByWork(ctx, store.FindActiveAgentByWorkParams(c.ref))
		if got := names[a.ID]; got != c.active || (err == nil) != (c.active != "") {
			t.Errorf("%+v: active %q %v, want %q", c.ref, got, err, c.active)
		}
		same("live", list(q.ListLiveAgentsByWork(ctx, store.ListLiveAgentsByWorkParams(c.ref))), active)
		same("removed", list(q.ListRemovedAgentsByWork(ctx, store.ListRemovedAgentsByWorkParams(c.ref))), c.removed)
		same("placed", list(q.ListPlacedAgentsByWorkRef(ctx, store.ListPlacedAgentsByWorkRefParams(c.ref))), c.refs)
		same("searched", list(q.SearchAgents(ctx, store.SearchAgentsParams{ByWork: true, QualifiedID: c.ref.QualifiedID, WorkID: c.ref.WorkID})), c.refs)
		in := store.ListAgentsByWorksParams{QualifiedIds: []string{c.ref.QualifiedID}, WorkIds: []string{c.ref.WorkID}}
		if c.ref.QualifiedID == "" {
			in = store.ListAgentsByWorksParams{BareWorkIds: []string{c.ref.WorkID}}
		}
		same("of the list", list(q.ListAgentsByWorks(ctx, in)), c.refs)
	}

	if missing, err := q.AreReadableIDsMissing(ctx); err != nil || !missing {
		t.Errorf("missing %v %v, with rows that lack theirs", missing, err)
	}
	if id, err := q.FindWorkIDByQualifiedID(ctx, "qits-1"); err != nil || id != itemOne {
		t.Errorf("qits-1 is %q %v", id, err)
	}
	_, err = pool.Exec(ctx, `update agent_worktree set readable_id_unknown_at = now() where work_qualified_id is null`)
	must(t, "unknown", err)
	if missing, err := q.AreReadableIDsMissing(ctx); err != nil || missing {
		t.Errorf("missing %v %v, with only rows of items nobody knows", missing, err)
	}

	// One ACTIVE agent per item by either id, however a second one names it.
	insert := func(work string, qualified *string) error {
		_, err := q.InsertAgent(ctx, store.InsertAgentParams{ID: uuid.New(), RepositoryID: "wrapper", WorkID: &work,
			WrapperBranch: ptr("b"), Harness: apigen.AgentHarnessClaude.String(), CreatedAt: at(9), WorkQualifiedID: qualified})
		return err
	}
	refused(t, "by the UUID, as the version before", insert(itemOne, nil), "23505", "uq_agent_worktree_active_work")
	refused(t, "by the qualified id", insert(uuid.NewString(), ptr("qits-1")), "23505", "uq_agent_worktree_active_work_qualified")
}

// A claim is its item's by the qualified id, and by the UUID when what it holds there is none.
func TestAnItemsClaimsAreFoundByItsQualifiedID(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	adhoc := func(name string) uuid.UUID {
		w, err := q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: "r1", Leader: name})
		must(t, "slot", err)
		a, err := q.InsertAdhocAgent(ctx, adhocAgent(w.ID, "p1", name, 1))
		must(t, "agent", err)
		return a.ID
	}
	claim := func(agent uuid.UUID, entity, qualified string) error {
		_, err := q.InsertStandingClaim(ctx, store.InsertStandingClaimParams{ID: uuid.New(), AgentID: agent, EntityID: &entity,
			QualifiedID: qualified, Archetype: "TICKET", Title: "x", ClaimedAt: at(2)})
		return err
	}
	fox, owl := adhoc("fox"), adhoc("owl")
	must(t, "claim", claim(fox, itemOne, "qits-1"))
	must(t, "claim", claim(owl, itemOne, itemOne)) // made without a qualified id
	must(t, "claim", claim(owl, itemThree, "ledger-1"))
	must(t, "claim", claim(owl, itemTwo, "qits-0")) // and without a number

	for _, c := range []struct {
		ref    workids.Ref
		agents []uuid.UUID
	}{
		{workids.RefOf(itemOne, "qits-1"), []uuid.UUID{fox, owl}}, {workids.RefOf(itemOne, ""), []uuid.UUID{fox, owl}},
		{workids.RefOf("qits-1", ""), []uuid.UUID{fox}}, {workids.RefOf(itemTwo, "qits-2"), []uuid.UUID{owl}},
		{workids.RefOf("ledger-1", ""), []uuid.UUID{owl}}, {workids.RefOf("other-1", ""), nil}, {workids.RefOf(itemThree, "qits-9"), nil},
	} {
		key := store.ListOpenStandingClaimsByEntityParams{QualifiedID: c.ref.QualifiedID, EntityID: c.ref.WorkID}
		open, err := q.ListOpenStandingClaimsByEntity(ctx, key)
		must(t, "open", err)
		n, err := q.CountOpenStandingClaimsByEntity(ctx, store.CountOpenStandingClaimsByEntityParams(key))
		must(t, "count", err)
		ids, err := q.ListActiveAdhocAgentIDsByClaimedEntity(ctx, store.ListActiveAdhocAgentIDsByClaimedEntityParams(key))
		must(t, "agents", err)
		if len(open) != len(c.agents) || int(n) != len(c.agents) || len(ids) != len(c.agents) {
			t.Errorf("%+v: %d claims, %d counted, %d agents; want %d", c.ref, len(open), n, len(ids), len(c.agents))
		}
		_, latest := q.FindLatestStandingClaimByEntity(ctx, store.FindLatestStandingClaimByEntityParams(key))
		if (latest == nil) != (len(c.agents) > 0) {
			t.Errorf("%+v: the latest: %v", c.ref, latest)
		}
		for _, a := range []uuid.UUID{fox, owl} {
			holds := slices.Contains(c.agents, a)
			_, one := q.FindOpenStandingClaimByAgentAndEntity(ctx, store.FindOpenStandingClaimByAgentAndEntityParams{AgentID: a, QualifiedID: key.QualifiedID, EntityID: key.EntityID})
			_, last := q.FindLatestStandingClaimByAgentAndEntity(ctx, store.FindLatestStandingClaimByAgentAndEntityParams{AgentID: a, QualifiedID: key.QualifiedID, EntityID: key.EntityID})
			n, err := q.CountExistingStandingClaim(ctx, store.CountExistingStandingClaimParams{AgentID: a, QualifiedID: key.QualifiedID, EntityID: key.EntityID, ClaimedAt: at(2)})
			must(t, "count", err)
			if (one == nil) != holds || (last == nil) != holds || (n > 0) != holds {
				t.Errorf("%+v: of the agent: %v, %v, %d; want %v", c.ref, one, last, n, holds)
			}
		}
	}
	refused(t, "an open claim twice", claim(fox, uuid.NewString(), "qits-1"), "23505", "uq_standing_agent_claim_open_qualified")
	must(t, "two claims with no number", claim(owl, uuid.NewString(), "qits-0"))
}

// The agents of a name are those of every project, ACTIVE and named ones only (qits-5428).
func TestTheAgentsOfANameAreFoundInEveryProject(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	for i, project := range []string{"p1", "p2", "p3"} {
		w, err := q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: "r1", Leader: project})
		must(t, "slot", err)
		a := adhocAgent(w.ID, project, "Fox", i+1)
		a.ProjectSlug = ptr(project)
		_, err = q.InsertAdhocAgent(ctx, a)
		must(t, "agent", err)
	}
	_, err := pool.Exec(ctx, `update agent_worktree set state = 'REMOVED' where project_id = 'p3'`)
	must(t, "removed", err)
	for name, want := range map[string]int{"fox": 2, "FOX": 2, "owl": 0, "": 0} {
		if got, err := q.ListActiveNamedAgentsByName(ctx, name); err != nil || len(got) != want {
			t.Errorf("%q: %d agents %v, want %d", name, len(got), err, want)
		}
	}
}

// A project's agents and waits are found by its slug, and by its UUID when a row has none.
func TestAProjectsRowsAreFoundByItsSlug(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	project, other := uuid.New(), uuid.New()
	named := func(p uuid.UUID, slug *string, name string) store.AgentWorktree {
		a, err := q.InsertProjectAgent(ctx, store.InsertProjectAgentParams{ID: uuid.New(), RepositoryID: "r1", ProjectID: ptr(p.String()),
			ProjectSlug: slug, AgentName: &name, Surface: ptr("s"), TokenKind: ptr("desk-session"), TokenContext: ptr(p.String()),
			Harness: apigen.AgentHarnessClaude.String(), RunState: apigen.AgentRunStateStopped.String(), CreatedAt: at(1)})
		must(t, name, err)
		return a
	}
	desk, unnamed := named(project, ptr("qits"), "desk"), named(project, nil, "lone")
	named(other, ptr("ledger"), "desk")
	wait := func(p uuid.UUID, slug *string) store.AgentWait {
		return insertWait(t, q, store.InsertWaitParams{ID: uuid.New(), DeskProjectID: &p, ProjectSlug: slug, Label: "w", CreatedAt: at(1)})
	}
	filled, old := wait(project, ptr("qits")), wait(project, nil)
	wait(other, ptr("ledger"))
	insertWait(t, q, store.InsertWaitParams{ID: uuid.New(), ProjectAgentSubject: ptr("tok"), ProjectAgentProjectID: &project,
		WorkID: ptr(uuid.New()), WorkQualifiedID: ptr("qits-1"), ProjectSlug: ptr("qits"), Label: "no desk's", CreatedAt: at(1)})

	if slug, err := q.FindProjectSlug(ctx, project.String()); err != nil || slug != "qits" {
		t.Errorf("the slug is %q %v", slug, err)
	}
	for _, slug := range []string{"qits", ""} {
		rows, err := q.ListActiveProjectAgents(ctx, store.ListActiveProjectAgentsParams{ProjectSlug: slug, ProjectID: project.String()})
		must(t, "agents", err)
		if len(rows) != 2 {
			t.Errorf("slug %q: %d agents", slug, len(rows))
		}
		for _, want := range []store.AgentWorktree{desk, unnamed} {
			a, err := q.FindActiveProjectAgent(ctx, store.FindActiveProjectAgentParams{ProjectSlug: slug, ProjectID: project.String(), AgentName: *want.AgentName})
			if err != nil || a.ID != want.ID {
				t.Errorf("slug %q: %s: %v", slug, *want.AgentName, err)
			}
		}
		waits, err := q.ListWaitsOfDesk(ctx, store.ListWaitsOfDeskParams{ProjectSlug: slug, ProjectID: project})
		must(t, "waits", err)
		n, err := q.CountOpenWaitsOfDesk(ctx, store.CountOpenWaitsOfDeskParams{ProjectSlug: slug, ProjectID: project})
		must(t, "count", err)
		if len(waits) != 2 || n != 2 || !slices.ContainsFunc(waits, func(w store.AgentWait) bool { return w.ID == filled.ID }) ||
			!slices.ContainsFunc(waits, func(w store.AgentWait) bool { return w.ID == old.ID }) {
			t.Errorf("slug %q: %d waits, %d counted", slug, len(waits), n)
		}
	}
	_, err := q.InsertProjectAgent(ctx, store.InsertProjectAgentParams{ID: uuid.New(), RepositoryID: "r1", ProjectID: ptr(uuid.NewString()),
		ProjectSlug: ptr("qits"), AgentName: ptr("Desk"), Surface: ptr("s"), TokenKind: ptr("desk-session"), TokenContext: ptr("c"),
		Harness: apigen.AgentHarnessClaude.String(), RunState: apigen.AgentRunStateStopped.String(), CreatedAt: at(1)})
	refused(t, "one name twice", err, "23505", "uq_agent_worktree_active_slug_name")
}

// Rows that violate a new unique index do not stop the start: the index is left out and told of, and the
// others are there (qits-4935).
func TestTheReadableKeysMigrateADatabaseThatViolatesThem(t *testing.T) {
	ctx := context.Background()
	for name, violate := range map[string]bool{"clean": false, "violated": true} {
		t.Run(name, func(t *testing.T) {
			pool := testkit.EmptyDatabase(t)
			_, err := db.Migrate(ctx, pool, migrationsUntil(t, "V0018"), db.MigrateOptions{})
			must(t, "migrate to V0017", err)
			agents := []uuid.UUID{uuid.New(), uuid.New()}
			for i, id := range agents {
				qualified := "qits-1"
				if i > 0 && !violate {
					qualified = "qits-2"
				}
				_, err := pool.Exec(ctx, `insert into agent_worktree (id, repository_id, work_id, work_qualified_id, wrapper_branch, created_at)
					values ($1, 'r1', $2, $3, 'b', now())`, id, uuid.NewString(), qualified)
				must(t, "agent", err)
				_, err = pool.Exec(ctx, `insert into standing_agent_claim (id, agent_id, entity_id, qualified_id, archetype, title, claimed_at)
					values ($1, $2, $3, $4, 'TICKET', 'x', now())`, uuid.New(), agents[0], uuid.NewString(), qualified)
				must(t, "claim", err)
			}
			_, err = db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{})
			must(t, "migrate", err)
			missing, err := store.New(pool).ListMissingReadableKeys(ctx)
			must(t, "missing", err)
			var want []string
			if violate {
				want = []string{"uq_agent_worktree_active_work_qualified", "uq_standing_agent_claim_open_qualified"}
			}
			if !slices.Equal(missing, want) {
				t.Errorf("missing are %q, want %q", missing, want)
			}
		})
	}
}

// Which rows have one id of their item alone, and which UUIDs stand for an unnamed item (qits-4935).
func TestWhichRowsHaveOneIDOfTheirItem(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, sql, args...)
		must(t, sql, err)
	}
	want := func(what string, unnamed, unlinked, dispatchable bool, items ...string) {
		t.Helper()
		missing, err := q.AreReadableIDsMissing(ctx)
		must(t, "missing", err)
		bare, err := q.AreUUIDsMissing(ctx)
		must(t, "uuids", err)
		work, err := q.AreWorkIDsMissing(ctx)
		must(t, "work ids", err)
		list, err := q.ListItemsNamedByUUIDAlone(ctx)
		must(t, "list", err)
		if missing != unnamed || bare != unlinked || work != dispatchable || !slices.Equal(list, items) {
			t.Errorf("%s: %v %v %v %q, want %v %v %v %q", what, missing, bare, work, list, unnamed, unlinked, dispatchable, items)
		}
	}
	want("no rows", false, false, false)
	a := newAgent(t, q, itemOne, 1)
	want("an agent with the UUID", true, false, false, itemOne)
	exec(`update agent_worktree set work_qualified_id = 'qits-1'`)
	want("with both", false, false, false)
	exec(`update agent_worktree set work_id = null`)
	want("with the qualified id", false, true, true)
	exec(`update agent_worktree set work_id = 'qits-1'`)
	want("in the UUID's place", false, true, true)
	exec(`update agent_worktree set work_id = $1`, itemOne)

	room, err := q.InsertProjectAgent(ctx, store.InsertProjectAgentParams{ID: uuid.New(), RepositoryID: "r1", ProjectID: ptr("p1"), ProjectSlug: ptr("qits"),
		AgentName: ptr("room"), Surface: ptr("s"), TokenKind: ptr("refinement"), TokenContext: ptr("7"), TokenEntity: ptr(itemTwo),
		Harness: apigen.AgentHarnessClaude.String(), RunState: apigen.AgentRunStateStopped.String(), CreatedAt: at(1)})
	must(t, "room", err)
	want("a session with the UUID", true, false, false, itemTwo)
	exec(`update agent_worktree set token_entity = null, token_entity_qualified_id = 'qits-2' where id = $1`, room.ID)
	want("a session with the qualified id", false, true, false)
	// A statement that does not say the UUID leaves the one a row has; another item's replaces it.
	exec(`update agent_worktree set token_entity = $2 where id = $1`, room.ID, itemTwo)
	for _, c := range []struct {
		newItem bool
		want    string
	}{{false, itemTwo}, {true, ""}} {
		_, err := q.UpdateProjectAgent(ctx, store.UpdateProjectAgentParams{ID: room.ID, RepositoryID: "r1", ProjectSlug: ptr("qits"), Surface: ptr("s"),
			TokenKind: ptr("refinement"), TokenContext: ptr("7"), TokenEntityQualifiedID: ptr("qits-2"), NewItem: c.newItem})
		must(t, "update", err)
		row, err := q.GetAgent(ctx, room.ID)
		must(t, "get", err)
		if got := row.TokenEntity; (got == nil) != (c.want == "") || got != nil && *got != c.want {
			t.Errorf("new item %v: the session's item is %v", c.newItem, got)
		}
	}
	exec(`delete from agent_worktree where id = $1`, room.ID)

	claim := func(entity *string, qualified string) {
		_, err := q.InsertStandingClaim(ctx, store.InsertStandingClaimParams{ID: uuid.New(), AgentID: a.ID, EntityID: entity, QualifiedID: qualified,
			Archetype: "TICKET", Title: "x", ClaimedAt: at(1)})
		must(t, "claim", err)
	}
	claim(ptr(itemThree), itemThree)
	want("a claim with the UUID", true, false, false, itemThree)
	exec(`delete from standing_agent_claim`)
	claim(nil, "ledger-1")
	want("a claim with the qualified id", false, true, false)
}
