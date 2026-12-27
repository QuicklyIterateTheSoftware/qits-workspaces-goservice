package transcripthost

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Recorder sums the usage in an agent's stored transcripts per agent and model, in agent_usage
// (qits-5566). Each message is claimed in transcript_usage_message, and only the messages this call
// claimed are added, in the claim's transaction: a chunk the store refused reads nothing, and a
// message whose lines span two chunks counts in the first.
type Recorder struct {
	DB    lifecycle.DB
	Store *Store
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

// RecordAppended counts the complete lines a chunk newly appended to one of the agent's files,
// [from, to) in bytes.
func (r *Recorder) RecordAppended(ctx context.Context, agent uuid.UUID, session, file string, from, to int64) error {
	var lines []string
	if err := r.Store.CompleteLines(agent, session, file, from, to, func(l string) { lines = append(lines, l) }); err != nil {
		return err
	}
	usages := FirstPerMessage(lines)
	for i, u := range usages {
		usages[i] = u.inFile(file)
	}
	return r.record(ctx, agent, session, usages)
}

func (r *Recorder) record(ctx context.Context, agent uuid.UUID, session string, usages []Usage) error {
	if len(usages) == 0 {
		return nil
	}
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)
	tx, err := r.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	q := store.New(tx)
	sums := map[string]store.AddAgentUsageParams{}
	for _, u := range usages {
		n, err := q.ClaimUsageMessage(ctx, store.ClaimUsageMessageParams{SessionID: session, MessageID: u.MessageID,
			AgentID: agent, RecordedAt: now})
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		model := "" // a message naming no model is its own group
		if u.Model != nil {
			model = *u.Model
		}
		sum := sums[model]
		sum.Messages++
		sum.InputTokens += u.InputTokens
		sum.OutputTokens += u.OutputTokens
		sum.CacheCreationTokens += u.CacheCreationTokens
		sum.CacheReadTokens += u.CacheReadTokens
		sums[model] = sum
	}
	for _, model := range slices.Sorted(maps.Keys(sums)) { // sorted, so that two replicas lock in one order
		sum := sums[model]
		sum.AgentID, sum.Model, sum.At = agent, model, now
		if err := q.AddAgentUsage(ctx, sum); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
