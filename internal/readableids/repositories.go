package readableids

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A repository's name stands beside its UUID in workspace, agent_worktree and agent_branch. Unlike the
// other readable ids it can change. Three things keep it right: a row gets it when it is written,
// RepositoryRenamed is followed, and the pass asks again for a name older than askNamesAgain, in case an
// event was missed. The UUID decides wherever a row has one, so a name that lags mistakes nothing.
//
// The git host says a name without a version, so what counts is when it was asked: repository_named_at,
// and nothing said earlier overwrites it. A deleted repository has no name to give; its rows are marked
// by the time alone.

const askNamesAgain = 24 * time.Hour

// EventRepositoryRenamed is the git host's event. It also publishes it when a repository is archived or
// brought back, which renames it.
const EventRepositoryRenamed = "RepositoryRenamed"

// ListenerID names the durable listener.
const ListenerID = "qits-workspaces-repository-names"

// Repositories is what is asked at the git host. *lifecycle.RepositoryClient is one.
type Repositories interface {
	Find(ctx context.Context, key string) (lifecycle.Repository, bool, error)
}

// repositories fills the names of one batch of repositories.
func (f *Filler) repositories(ctx context.Context, q *store.Queries) (more bool, _ error) {
	if f.Repositories == nil {
		return false, nil
	}
	ids, err := q.ListRepositoriesToName(ctx, store.ListRepositoriesToNameParams{
		AskedBefore: f.now().Add(-askNamesAgain), Skip: f.skipped(), MaxRepositories: maxItems})
	if err != nil {
		return false, err
	}
	failures, written := 0, int64(0)
	for _, id := range ids {
		n, err := nameRepository(ctx, q, f.Repositories, id, f.now())
		if ctx.Err() != nil {
			return false, nil
		}
		var asked *askError
		if errors.As(err, &asked) {
			f.later(id)
			if !f.githostAway {
				f.githostAway = true
				f.Log.Info("the git host could not be asked for a repository's name; tried again until it can", "repository", id, "error", err)
			}
			if failures++; failures == maxFailures {
				break
			}
			continue
		}
		if err != nil {
			return false, err
		}
		f.githostAway, failures = false, 0
		written += n
	}
	return len(ids) == maxItems && written > 0, nil
}

type askError struct{ error }

// nameRepository writes what the git host says of the repository now to its rows.
func nameRepository(ctx context.Context, q *store.Queries, from Repositories, id string, now time.Time) (int64, error) {
	asked, cancel := context.WithTimeout(ctx, lookupLimit)
	defer cancel()
	r, found, err := from.Find(asked, id)
	if err != nil {
		return 0, &askError{err}
	}
	var project, name *string // none for one that is not there, or that has no name or no project's slug
	if found {
		project, name = r.Ref().Names()
	}
	in := store.NameWorkspaceRepositoryParams{RepositoryID: id, Project: project, Name: name, At: now}
	total := int64(0)
	for _, write := range []func() (int64, error){
		func() (int64, error) { return q.NameWorkspaceRepository(ctx, in) },
		func() (int64, error) { return q.NameAgentRepository(ctx, store.NameAgentRepositoryParams(in)) },
		func() (int64, error) { return q.NameBranchRepository(ctx, store.NameBranchRepositoryParams(in)) },
	} {
		n, err := write()
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

// Renames follows RepositoryRenamed.
type Renames struct {
	DB           DB
	Repositories Repositories
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// Listener is the durable listener. An event that could not be applied to every row is delivered again.
func (r *Renames) Listener() eventstream.Listener {
	return eventstream.Listener{
		ConsumerID: ListenerID,
		Names:      []string{EventRepositoryRenamed},
		Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
			return r.On(ctx, f)
		},
	}
}

// On applies one event. Rows with the UUID get the name the git host says now, so events may come late,
// twice or in another order. A row without one has only the old name to be found by: it follows when it
// got that name before the rename.
func (r *Renames) On(ctx context.Context, f eventstream.Frame) error {
	var e struct {
		ProjectID    string    `json:"projectId"` // the project's slug
		RepositoryID string    `json:"repositoryId"`
		OldName      string    `json:"oldName"`
		NewName      string    `json:"newName"`
		RenamedAt    time.Time `json:"renamedAt"`
	}
	if err := f.Decode(&e); err != nil {
		return nil // no delivery makes it readable
	}
	at := e.RenamedAt
	if at.IsZero() {
		at = f.OccurredAt
	}
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	q := store.New(r.DB)
	if e.RepositoryID != "" {
		if _, err := nameRepository(ctx, q, r.Repositories, e.RepositoryID, now()); err != nil {
			return err
		}
	}
	project := strings.ToLower(strings.TrimSpace(e.ProjectID))
	if project != "" && e.OldName != "" && e.NewName != "" && e.OldName != e.NewName {
		if err := r.rename(ctx, store.RenameWorkspaceRepositoryParams{Project: project, OldName: e.OldName, NewName: e.NewName, At: at}); err != nil {
			return err
		}
	}
	behind, err := q.CountRepositoryRowsBehind(ctx, store.CountRepositoryRowsBehindParams{
		RepositoryID: e.RepositoryID, Project: project, OldName: e.OldName, At: at})
	if err == nil && behind > 0 {
		err = fmt.Errorf("%d rows of the renamed repository %s were busy", behind, e.OldName)
	}
	return err
}

func (r *Renames) rename(ctx context.Context, in store.RenameWorkspaceRepositoryParams) error {
	tx, err := r.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := store.New(tx)
	if _, err := q.RenameWorkspaceRepository(ctx, in); err != nil {
		return err
	}
	if _, err := q.RenameAgentRepository(ctx, store.RenameAgentRepositoryParams(in)); err != nil {
		return err
	}
	if _, err := q.DropBranchesUnderTakenName(ctx, store.DropBranchesUnderTakenNameParams{
		Project: in.Project, OldName: in.OldName, NewName: in.NewName, At: in.At}); err != nil {
		return err
	}
	if _, err := q.RenameBranchRepository(ctx, store.RenameBranchRepositoryParams(in)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
