package readableids_test

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/readableids"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func slugLine(t *testing.T, run func(log *slog.Logger)) string {
	t.Helper()
	logs := &testkit.Logs{}
	run(slog.New(slog.NewTextHandler(logs, nil)))
	lines := logs.Take()
	if len(lines) != 1 {
		t.Fatalf("logged %q", lines)
	}
	return lines[0]
}

const insertStanding = `insert into agent_worktree (id, repository_id, kind, project_id, project_slug, agent_name, surface, harness, state, run_state, created_at, queued_at)
	values (gen_random_uuid(), 'r1', 'STANDING', $1, $2, $3, 's', 'CLAUDE', 'ACTIVE', 'QUEUED', now(), now())`

func TestTheSlugsAreCountedAtTheStart(t *testing.T) {
	pool, ctx := testkit.Database(t), context.Background()
	count := func(log *slog.Logger) { readableids.LogProjectSlugs(ctx, pool, log) }
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	says := func(line string, parts ...string) {
		t.Helper()
		for _, p := range parts {
			if !strings.Contains(line, p) {
				t.Errorf("%q is not in %s", p, line)
			}
		}
		if strings.Contains(line, project) {
			t.Errorf("an id is in %s", line)
		}
	}
	exec(insertStanding, project, "qits", "developer")
	exec(`insert into agent_worktree (id, repository_id, kind, agent_name, surface, harness, state, run_state, created_at, queued_at)
		values (gen_random_uuid(), 'r1', 'WORKER', 'worker-1', 's', 'CLAUDE', 'ACTIVE', 'QUEUED', now(), now())`) // of no project
	says(slugLine(t, count), "level=INFO", "agentsWithoutSlug=0", "waitsWithoutSlug=0", "uniqueIndexOnSlug=true")

	exec(insertStanding, project, nil, "old")
	says(slugLine(t, count), "level=WARN", "agentsWithoutSlug=1", "waitsWithoutSlug=0", "uniqueIndexOnSlug=true")
	exec("delete from agent_worktree where project_slug is null")

	// As the version before writes the wait of a desk whose slug it does not know: with the UUID in the same row.
	exec(`insert into agent_wait (id, desk_project_id, label, state, created_at) values (gen_random_uuid(), $1, 'old', 'OPEN', now())`, project)
	says(slugLine(t, count), "level=WARN", "agentsWithoutSlug=0", "waitsWithoutSlug=1")
	exec("delete from agent_wait")

	exec("drop index uq_agent_worktree_active_slug_name")
	says(slugLine(t, count), "level=WARN", "agentsWithoutSlug=0", "waitsWithoutSlug=0", "uniqueIndexOnSlug=false")

	ended, cancel := context.WithCancel(ctx)
	cancel()
	says(slugLine(t, func(log *slog.Logger) { readableids.LogProjectSlugs(ended, pool, log) }), "level=WARN", "error=")
}
