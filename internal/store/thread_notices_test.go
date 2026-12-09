package store_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// A comment revision's notice is claimed once per agent; the nil agent claims
// its Unattended announcement (qits-3639).
func TestThreadNoticeQueries(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	claim := func(comment string, revision int32, agent uuid.UUID) int64 {
		t.Helper()
		n, err := q.ClaimThreadNotice(ctx, store.ClaimThreadNoticeParams{CommentID: comment, Revision: revision,
			AgentID: agent, NoticedAt: at(1)})
		must(t, "claim", err)
		return n
	}
	a, b := uuid.New(), uuid.New()
	for _, c := range []struct {
		comment  string
		revision int32
		agent    uuid.UUID
		want     int64
	}{
		{"c-1", 1, a, 1},
		{"c-1", 1, a, 0},        // told already
		{"c-1", 1, b, 1},        // another agent
		{"c-1", 2, a, 1},        // another revision
		{"c-2", 1, a, 1},        // another comment
		{"c-1", 1, uuid.Nil, 1}, // the revision's Unattended
		{"c-1", 1, uuid.Nil, 0},
	} {
		if got := claim(c.comment, c.revision, c.agent); got != c.want {
			t.Fatalf("%+v: claimed %d", c, got)
		}
	}
}
