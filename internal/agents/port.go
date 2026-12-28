package agents

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Port is the lifecycle's Agents port over the machinery.
func (s *Service) Port() lifecycle.Agents { return port{s} }

type port struct{ s *Service }

func (p port) Kick() { p.s.Kick() }

func (p port) ContainerStopped(ctx context.Context, rowID int64, repositoryID, by, reason string) {
	p.s.containerStopped(ctx, rowID, repositoryID, by, reason)
}

func (p port) StopAsked(ctx context.Context, rowID int64, by string) { p.s.stopAsked(ctx, rowID, by) }

// Deliver hands the platform's text (the OOM notice) to an agent as a turn.
// The platform never wakes a STOPPED agent.
func (p port) Deliver(ctx context.Context, agentID, text string) {
	id, err := uuid.Parse(agentID)
	if err != nil {
		return
	}
	if _, err := p.s.Deliver(ctx, id, text, false, ""); err != nil {
		p.s.log().Warn("the platform's turn was not delivered to an agent", "agent", agentID, "error", err)
	}
}

// LoginsChanged: a target's sign-in moved; the agents' attention is
// evaluated again, off the caller.
func (p port) LoginsChanged() {
	p.s.sink.submit(func(ctx context.Context) { p.s.ReevaluateAll(ctx) })
}

func (p port) Unqueued(int64, string) { p.s.Kick() }

func (p port) Working(a store.AgentWorktree) lifecycle.Work { return p.s.activity.workOf(a) }

// DeskMentionsID is the desk-mention listener's consumer id.
const DeskMentionsID = "qits-workspaces-goservice.DeskMentions"

// NameEntityCommented is the event the desk-mention listener reads.
const NameEntityCommented = "EntityCommented"

// Listeners are the agent machinery's durable listeners: the desk mention
// (Java DeskMentionListener) records when an item's thread asked @desk, and
// the thread notices (qits-3639) tell agents of review-thread comments, and
// the branch-delivery notices (qits-4036) tell a branch's agent that it
// failed, conflicted or moved. The leader listener (qits-5568) ends the ad-hoc
// agents of a person who was deleted.
func (s *Service) Listeners() []eventstream.Listener {
	return []eventstream.Listener{{
		ConsumerID: DeskMentionsID,
		Names:      []string{NameEntityCommented},
		Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
			return s.onEntityCommented(ctx, f)
		},
	}, s.threadListener(), s.deliveryListener(), s.standingListener(), s.leaderListener()}
}

// maxMentions bounds the mentions read of one comment.
const maxMentions = 100

func (s *Service) onEntityCommented(ctx context.Context, f eventstream.Frame) error {
	var e struct {
		EntityID    string     `json:"entityId"`
		QualifiedID string     `json:"qualifiedId"`
		Mentions    []string   `json:"mentions"`
		CommentedAt *time.Time `json:"commentedAt"`
	}
	if err := f.Decode(&e); err != nil {
		// A payload that does not bind is settled, not retried.
		s.log().Debug("an EntityCommented did not bind; ignored", "event", f.ID, "error", err)
		return nil
	}
	desk := false
	for i, m := range e.Mentions {
		if i == maxMentions {
			break
		}
		if strings.EqualFold(strings.TrimSpace(m), "desk") {
			desk = true
		}
	}
	if !desk {
		return nil
	}
	item, err := s.eventRef(ctx, e.EntityID, e.QualifiedID)
	if err != nil || item.IsZero() {
		return err
	}
	at := f.OccurredAt
	if e.CommentedAt != nil {
		at = *e.CommentedAt
	}
	s.OnDeskMention(ctx, item, at)
	return nil
}
