package transcripthost

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// EventUsageRecorded is the event a newly counted usage is announced as.
const EventUsageRecorded = "AgentUsageRecorded"

// Twins name an event's ids for people (Java EventTwins): the work item's qualified id beside
// its id, and a project's slug in place of its id. "" when a name cannot be had: the event goes
// out without it.
type Twins interface {
	WorkQualifiedID(ctx context.Context, workID string) string
	ProjectSlug(ctx context.Context, projectID string) string
}

// usageRecorded is AgentUsageRecorded's payload, the Java record's fields. A null field is left
// out, as the Java library's canonical JSON does it.
type usageRecorded struct {
	AgentID             string  `json:"agentId"`
	WorkID              *string `json:"workId,omitempty"`
	WorkspaceID         *string `json:"workspaceId,omitempty"`
	ProjectID           *string `json:"projectId,omitempty"`
	ProjectSlug         string  `json:"projectSlug,omitempty"`
	SessionID           string  `json:"sessionId"`
	Model               *string `json:"model,omitempty"`
	Messages            int     `json:"messages"`
	InputTokens         int64   `json:"inputTokens"`
	OutputTokens        int64   `json:"outputTokens"`
	CacheCreationTokens int64   `json:"cacheCreationTokens"`
	CacheReadTokens     int64   `json:"cacheReadTokens"`
	WorkQualifiedID     *string `json:"workQualifiedId,omitempty"`
}

// Recorder counts the usage in an agent's stored transcript once and announces it
// (TranscriptUsageRecorder, qits-2675). Each message is claimed in transcript_usage_message, and
// only the messages this call claimed are summed: a chunk the store refused reads nothing, and a
// message whose lines span two chunks counts in the first. One event per (session, model) with
// a newly counted message, after the claims committed.
type Recorder struct {
	DB    lifecycle.DB
	Store *Store
	Bus   lifecycle.Publisher
	// Repositories names an agent's project; a lookup that fails leaves it out.
	Repositories lifecycle.Repositories
	// Twins, when set, adds the readable twins.
	Twins Twins
	Log   *slog.Logger
	// Now is the clock; time.Now when nil.
	Now func() time.Time

	mu       sync.Mutex
	projects map[string]string
}

// RecordAppended counts the complete lines a chunk newly appended to one of the agent's files,
// [from, to) in bytes, and answers the events it announced.
func (r *Recorder) RecordAppended(ctx context.Context, agent store.AgentWorktree, session, file string, from, to int64) (int, error) {
	var lines []string
	if err := r.Store.CompleteLines(agent.ID, session, file, from, to, func(l string) { lines = append(lines, l) }); err != nil {
		return 0, err
	}
	return r.record(ctx, agent, session, FirstPerMessage(lines))
}

func (r *Recorder) record(ctx context.Context, agent store.AgentWorktree, session string, usages []Usage) (int, error) {
	if len(usages) == 0 {
		return 0, nil
	}
	now := r.now().UTC().Truncate(time.Microsecond)
	tx, err := r.DB.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	q := store.New(tx)
	var counted []Usage
	for _, u := range usages {
		n, err := q.ClaimUsageMessage(ctx, store.ClaimUsageMessageParams{SessionID: session, MessageID: u.MessageID,
			AgentID: agent.ID, RecordedAt: now})
		if err != nil {
			return 0, err
		}
		if n == 1 {
			counted = append(counted, u)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	if len(counted) == 0 {
		return 0, nil
	}
	// Grouped by model in the order first counted; a message naming no model is its own group.
	type key struct {
		model string
		named bool
	}
	var order []key
	groups := map[key][]Usage{}
	for _, u := range counted {
		k := key{}
		if u.Model != nil {
			k = key{model: *u.Model, named: true}
		}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], u)
	}
	workspace := agent.WorkspaceID
	if workspace == nil {
		workspace = agent.StartedWorkspaceID
	}
	var workspaceID *string
	if workspace != nil {
		s := strconv.FormatInt(*workspace, 10)
		workspaceID = &s
	}
	projectID := r.projectOf(ctx, agent.Repository().Key())
	workID := agent.WorkID
	var qualified *string
	var projectSlug string // beside projectId, "" when it is not known
	if r.Twins != nil {
		if projectID != nil {
			if slug := r.Twins.ProjectSlug(ctx, *projectID); slug != "" {
				projectID = &slug
				if !workids.IsUUID(slug) {
					projectSlug = slug
				}
			}
		}
		if workID != nil && *workID != "" {
			if q := r.Twins.WorkQualifiedID(ctx, *workID); q != "" {
				qualified = &q
			}
		}
	}
	for _, k := range order {
		p := usageRecorded{AgentID: agent.ID.String(), WorkID: workID, WorkspaceID: workspaceID, ProjectID: projectID, ProjectSlug: projectSlug,
			SessionID: session, WorkQualifiedID: qualified}
		if k.named {
			m := k.model
			p.Model = &m
		}
		var newest *time.Time
		for _, u := range groups[k] {
			p.Messages++
			p.InputTokens += u.InputTokens
			p.OutputTokens += u.OutputTokens
			p.CacheCreationTokens += u.CacheCreationTokens
			p.CacheReadTokens += u.CacheReadTokens
			if u.At != nil && (newest == nil || u.At.After(*newest)) {
				newest = u.At
			}
		}
		at := now
		if newest != nil {
			at = *newest
		}
		if r.Bus == nil {
			continue
		}
		if _, err := r.Bus.Publish(ctx, eventstream.Event{Name: EventUsageRecorded, OccurredAt: at, Payload: p}); err != nil {
			r.log().Warn("AgentUsageRecorded was not published", "agent", agent.ID, "session", session, "error", err)
		}
	}
	return len(order), nil
}

// projectOf is the repository's project, remembered once known; nil when qits-projects cannot
// name it.
func (r *Recorder) projectOf(ctx context.Context, repositoryID string) *string {
	if repositoryID == "" || r.Repositories == nil {
		return nil
	}
	r.mu.Lock()
	known, ok := r.projects[repositoryID]
	r.mu.Unlock()
	if ok {
		return &known
	}
	repo, found, err := r.Repositories.Find(ctx, repositoryID)
	if err != nil || !found || repo.ProjectID == "" {
		return nil
	}
	r.mu.Lock()
	if r.projects == nil {
		r.projects = map[string]string{}
	}
	r.projects[repositoryID] = repo.ProjectID
	r.mu.Unlock()
	return &repo.ProjectID
}

func (r *Recorder) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Recorder) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}
