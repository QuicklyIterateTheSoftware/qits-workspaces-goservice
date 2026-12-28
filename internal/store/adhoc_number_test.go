package store_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/migrations"
)

func numberOf(a store.AgentWorktree) int32 {
	if a.AdhocNumber == nil {
		return 0
	}
	return *a.AdhocNumber
}

// The lowest number that no ACTIVE agent has, over all projects (qits-5788).
func TestTheNumberOfAnAdhocAgent(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	w, err := q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: "r1", Leader: "alice"})
	must(t, "slot", err)
	add := func(project, name string, want int32) store.AgentWorktree {
		t.Helper()
		in := adhocAgent(w.ID, project, name, 1)
		in.Numbered = want != 0
		a, err := q.InsertAdhocAgent(ctx, in)
		must(t, name, err)
		if numberOf(a) != want {
			t.Fatalf("%s has %d, want %d", name, numberOf(a), want)
		}
		return a
	}
	one := add("p1", "a", 1)
	two := add("p2", "b", 2)
	add("p1", "named", 0)
	add("p1", "named-too", 0)
	three := add("p1", "c", 3)
	for _, a := range []store.AgentWorktree{one, two} {
		a.State = apigen.AgentStateRemoved.String()
		save(t, q, a)
	}
	three.AdhocNumber, three.RunState = nil, apigen.AgentRunStateStopped.String()
	save(t, q, three) // an update leaves it
	add("p2", "d", 1)
	add("p1", "e", 2)
	add("p1", "f", 4)

	_, err = pool.Exec(ctx, "update agent_worktree set adhoc_number = 1 where id = $1", three.ID)
	refused(t, "a taken number", err, "23505", "uq_agent_worktree_active_adhoc_number")
	_, err = pool.Exec(ctx, "update agent_worktree set adhoc_number = 0 where id = $1", three.ID)
	refused(t, "no number", err, "23514", "ck_agent_worktree_adhoc_number")
	_, err = pool.Exec(ctx, "update agent_worktree set adhoc_number = 9 where id = $1", newAgent(t, q, "1", 1).ID)
	refused(t, "a work agent's", err, "23514", "ck_agent_worktree_adhoc_number")
}

// V0049 numbers the ACTIVE agents with a made-up name, oldest first.
func TestAdhocAgentsInUseGetANumber(t *testing.T) {
	ctx := context.Background()
	pool := testkit.EmptyDatabase(t)
	_, err := db.Migrate(ctx, pool, migrationsUntil(t, "V0049"), db.MigrateOptions{})
	must(t, "migrate to V0048", err)
	var slot int64
	must(t, "slot", pool.QueryRow(ctx, `insert into workspace (workspace_id, repository_id, status, runtime_status, adhoc, leader)
		values ('ws-1', 'r1', 'ACTIVE', 'STOPPED', true, 'alice') returning id`).Scan(&slot))
	want := map[string]int32{}
	for i, a := range []struct {
		project, name, state, run string
		number                    int32
	}{
		{"p1", "adhoc-coral-lynx", "ACTIVE", "RUNNING", 5},
		{"p1", "adhoc-pearl-otter", "ACTIVE", "STOPPED", 4},
		{"p1", "adhoc-red-fox", "ACTIVE", "RUNNING", 0}, // no colour of ours
		{"p2", "adhoc-pearl-otter", "ACTIVE", "RUNNING", 3},
		{"p1", "adhoc-teal-owl-2", "ACTIVE", "RUNNING", 0},
		{"p1", "adhoc-teal-wren", "REMOVED", "STOPPED", 0},
		{"p1", "fox", "ACTIVE", "RUNNING", 0},
		{"p3", "adhoc-violet-wren", "ACTIVE", "RUNNING", 2},
		{"p1", "adhoc-amber-badger", "ACTIVE", "RUNNING", 1},
	} {
		id := uuid.New()
		_, err := pool.Exec(ctx, `insert into agent_worktree (id, workspace_id, repository_id, kind, project_slug, agent_name, wrapper_branch, harness, state, run_state, created_at)
			values ($1, $2, 'r1', 'ADHOC', $3, $4, 'external/' || $4, 'CLAUDE', $5, $6, $7)`, id, slot, a.project, a.name, a.state, a.run, at(20-i))
		must(t, a.name, err)
		want[id.String()] = a.number
	}
	_, err = db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{})
	must(t, "migrate", err)
	for id, number := range want {
		a, err := store.New(pool).GetAgent(ctx, uuid.MustParse(id))
		must(t, "get", err)
		if numberOf(a) != number {
			t.Errorf("%s of %s has %d, want %d", *a.AgentName, *a.ProjectSlug, numberOf(a), number)
		}
	}
}
