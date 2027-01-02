package agents

import (
	"context"
	"strconv"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// SetHarnessPinned opts an ACTIVE agent in or out of automatic weekly-quota transitions (qits-6209).
// It is idempotent when harnessPinned already equals pinned.
func (s *Service) SetHarnessPinned(ctx context.Context, id uuid.UUID, pinned bool, c *auth.Claims, by string) (Agent, error) {
	if err := s.MayPrompt(ctx, id, c); err != nil {
		return Agent{}, err
	}
	var updated store.AgentWorktree
	changed := false
	err := s.tx(ctx, func(q *store.Queries) error {
		row, err := lockedLive(ctx, q, id)
		if err != nil {
			return err
		}
		if row.State != apigen.AgentStateActive.String() {
			return conflict(CodeNotActive, "Agent "+id.String()+" is "+row.State+"; only an ACTIVE agent may change harness pinning.")
		}
		if row.HarnessPinned == pinned {
			updated = row
			return nil
		}
		row, err = q.SetAgentHarnessPinned(ctx, store.SetAgentHarnessPinnedParams{
			ID:            id,
			HarnessPinned: pinned,
		})
		if err != nil {
			return err
		}
		updated = row
		changed = true
		return nil
	})
	if err != nil {
		return Agent{}, err
	}
	if changed {
		verb := "harness-unpinned"
		if pinned {
			verb = "harness-pinned"
		}
		s.audit(updated, verb, by, strconv.FormatBool(!pinned), strconv.FormatBool(pinned))
		s.Feed.AgentsChanged(id.String())
		s.settled(ctx, updated)
	}
	return s.view(ctx, updated)
}
