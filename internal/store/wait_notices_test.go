package store_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// A joined branch's notice is claimed once per wait; the OPEN preset waits are
// listed oldest first; a wait's notices go with it (qits-3651).
func TestWaitNoticeQueries(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	a := newAgent(t, q, "w1", 1)

	insertWait(t, q, agentWait(a.ID, "BranchDeliveryChanged", 1))
	p := agentWait(a.ID, "BranchDeliveryChanged", 3)
	p.Preset = ptr("BRANCH")
	branch := insertWait(t, q, p)
	p = agentWait(a.ID, "ReleaseRequestStateChanged", 2)
	p.Preset = ptr("RELEASE_REQUEST")
	request := insertWait(t, q, p)
	p = agentWait(a.ID, "BranchDeliveryChanged", 4)
	p.Preset = ptr("BRANCH")
	closed := insertWait(t, q, p)
	closed.State, closed.ClosedAt = apigen.AgentWaitStateMatched.String(), ptr(at(5))
	_, err := q.UpdateWait(ctx, waitUpdate(closed))
	must(t, "close", err)
	open, err := q.ListOpenPresetWaits(ctx)
	must(t, "list", err)
	sameWaits(t, "open preset waits", open, request, branch)

	claim := func(wait uuid.UUID, repository, branch string) int64 {
		t.Helper()
		n, err := q.ClaimWaitNotice(ctx, store.ClaimWaitNoticeParams{WaitID: wait, Repository: repository,
			Branch: branch, EventID: uuid.New(), NoticedAt: at(5)})
		must(t, "claim", err)
		return n
	}
	for _, c := range []struct {
		wait               uuid.UUID
		repository, branch string
		want               int64
	}{
		{branch.ID, "qits-ci-service", "ticket/qits-1", 1},
		{branch.ID, "qits-ci-service", "ticket/qits-1", 0},  // told already
		{branch.ID, "qits-ci-frontend", "ticket/qits-1", 1}, // another repository
		{branch.ID, "qits-ci-service", "ticket/qits-2", 1},  // another branch
		{request.ID, "qits-ci-service", "ticket/qits-1", 1}, // another wait
	} {
		if got := claim(c.wait, c.repository, c.branch); got != c.want {
			t.Fatalf("%+v: claimed %d", c, got)
		}
	}

	_, err = pool.Exec(ctx, `delete from agent_wait where id = $1`, branch.ID)
	must(t, "delete wait", err)
	var left int
	must(t, "count", pool.QueryRow(ctx, `select count(*) from wait_notice where wait_id = $1`, branch.ID).Scan(&left))
	if left != 0 {
		t.Fatalf("%d notices outlived their wait", left)
	}
}
