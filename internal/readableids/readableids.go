// Package readableids fills the readable ids that stand beside the UUIDs of work items, projects and
// repositories (repositories.go) in the tables (qits-4935), and counts the rows of living things that lack one.
//
// Agents, claims and waits are found by them. A row that lacks the one of its item is found by the item's
// UUID; a wait that lacks its project's slug is found by nobody. A row that knows its readable id when it is
// written has it from there; the others, those from before the columns and those the version before this one
// writes during a deployment, get it here: in small batches, by one replica at a time, each id asked
// once. An id qits-projects does not know is marked on its rows and not asked for again. A qualified id
// and a slug never change (qits-4866), so what is written stays right.
package readableids

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// Metric is the gauge of the living rows without a readable id, by row (what they name) and state:
// pending, or unknown when qits-projects or the git host does not know the id.
const Metric = "qits.workspaces.readable_ids.missing"

const (
	startAfter = 10 * time.Second
	// every is the time between two passes with nothing left to do, pause between two batches.
	every = time.Minute
	pause = 2 * time.Second
	// maxItems is how many work items one batch asks for, maxWaits how many waits.
	maxItems = 20
	maxWaits = 500
	// passLimit bounds a pass, which holds a connection for its lock, and lookupLimit one question.
	passLimit   = time.Minute
	lookupLimit = 10 * time.Second
	// retryAfter is how long an item that could not be asked for is left out, so that it does not stand
	// before the others. maxFailures in a row end a batch.
	retryAfter  = 5 * time.Minute
	maxFailures = 3
	// maxKnown is how many answers are kept for rows that were busy.
	maxKnown = 20_000
)

// Projects is what the pass asks qits-projects. *agents.ProjectsClient is one.
type Projects interface {
	WorkItem(ctx context.Context, ref string) (agents.WorkItem, bool, error)
	ProjectSlug(ctx context.Context, id string) (string, error)
}

// DB is what the pass needs of the database. *db.Pool is one.
type DB interface {
	store.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Filler is one replica's pass. It is used by one goroutine.
type Filler struct {
	DB       DB
	Projects Projects
	// Repositories is the git host, for the names of repositories; nil fills none.
	Repositories Repositories
	Log          *slog.Logger
	// Now is the clock; nil is time.Now.
	Now func() time.Time

	known       map[string]string    // an item's qualified id as answered, "" for one that is not there
	retryAt     map[string]time.Time // the items that could not be asked for
	away        bool                 // qits-projects answered nothing in the last pass that asked, and that is logged
	told        map[string]bool      // the items logged as failing while others were answered
	counted     string               // the counts logged last
	githostAway bool                 // a name could not be asked for, and that is logged

	// What qits-projects answered in this pass.
	answers int
	failed  map[string]error
}

func (f *Filler) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

// Run fills and counts until ctx ends.
func (f *Filler) Run(ctx context.Context) {
	checked := false
	for wait := startAfter; ; {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = every
		more, err := f.Pass(ctx)
		if more {
			wait = pause
		}
		if err == nil {
			_, err = f.Count(ctx)
		}
		if err == nil && !checked {
			err = f.checkKeys(ctx)
			checked = err == nil
		}
		if err != nil && ctx.Err() == nil {
			f.Log.Warn("the readable ids could not be filled or counted; tried again", "error", err)
		}
	}
}

// Pass fills one batch, unless another replica is at it. more tells that there is more to do now. That
// qits-projects cannot be asked is no error: the rows stay as they are.
func (f *Filler) Pass(ctx context.Context) (more bool, _ error) {
	ctx, cancel := context.WithTimeout(ctx, passLimit)
	defer cancel()
	tx, err := f.DB.Begin(ctx)
	if err != nil {
		return false, err
	}
	// The transaction only holds the lock: each write below is committed by itself.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if mine, err := store.New(tx).TryLockReadableIDs(ctx); err != nil || !mine {
		return false, err
	}
	f.answers, f.failed = 0, map[string]error{}
	defer f.logAnswers()
	q := store.New(f.DB)
	waits, err := f.waits(ctx, q)
	if err != nil {
		return false, err
	}
	items, err := f.items(ctx, q)
	if err != nil {
		return false, err
	}
	repositories, err := f.repositories(ctx, q)
	return waits || items || repositories, err
}

// waits fills the slugs of the projects that hold waits.
func (f *Filler) waits(ctx context.Context, q *store.Queries) (more bool, _ error) {
	rows, err := q.WaitsWithoutSlug(ctx, maxWaits)
	if err != nil {
		return false, err
	}
	var projects []uuid.UUID
	of := map[uuid.UUID][]uuid.UUID{}
	for _, w := range rows {
		if of[w.ProjectID] == nil {
			projects = append(projects, w.ProjectID)
		}
		of[w.ProjectID] = append(of[w.ProjectID], w.ID)
	}
	failures, written := 0, int64(0)
	for _, id := range projects {
		slug, err := f.slug(ctx, id.String())
		if ctx.Err() != nil {
			return false, nil
		}
		if err != nil {
			f.failed["the project "+id.String()] = err
			if failures++; failures == maxFailures {
				break
			}
			continue
		}
		f.answers++
		var n int64
		if slug == "" {
			n, err = q.MarkWaitProjectUnknown(ctx, store.MarkWaitProjectUnknownParams{Ids: of[id], At: f.now()})
			if n > 0 {
				f.Log.Info("qits-projects knows no such project; its waits get no slug", "project", id.String(), "waits", n)
			}
		} else {
			n, err = q.FillWaitProjectSlug(ctx, store.FillWaitProjectSlugParams{Ids: of[id], Slug: slug})
		}
		if err != nil {
			return false, err
		}
		written += n
	}
	return len(rows) == maxWaits && written > 0, nil
}

func (f *Filler) slug(ctx context.Context, project string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupLimit)
	defer cancel()
	return f.Projects.ProjectSlug(ctx, project)
}

// skipped are the ids that failed a moment ago.
func (f *Filler) skipped() []string {
	skip := []string{}
	for item, at := range f.retryAt {
		if f.now().Before(at) {
			skip = append(skip, item)
		} else {
			delete(f.retryAt, item)
		}
	}
	return skip
}

// items fills the qualified ids of one batch of work items.
func (f *Filler) items(ctx context.Context, q *store.Queries) (more bool, _ error) {
	items, err := q.ListItemsWithoutReadableID(ctx, store.ListItemsWithoutReadableIDParams{Skip: f.skipped(), MaxItems: maxItems})
	if err != nil {
		return false, err
	}
	failures, written := 0, int64(0)
	for _, item := range items {
		qualified, err := f.ask(ctx, item)
		if ctx.Err() != nil {
			return false, nil // the pass took too long, or the service stops: nothing is wrong with the item
		}
		if err != nil {
			f.failed[item] = err
			f.later(item)
			if failures++; failures == maxFailures {
				break
			}
			continue
		}
		failures = 0
		n, err := f.write(ctx, q, item, qualified)
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == uniqueViolation {
			// Another ACTIVE agent has this qualified id under another UUID. Its row stays found by its UUID.
			f.failed[item] = err
			f.later(item)
			continue
		}
		if err != nil {
			return false, err
		}
		written += n
	}
	return len(items) == maxItems && written > 0, nil
}

const uniqueViolation = "23505"

// later leaves an item out for retryAfter.
func (f *Filler) later(item string) {
	if f.retryAt == nil {
		f.retryAt = map[string]time.Time{}
	}
	f.retryAt[item] = f.now().Add(retryAfter)
}

// checkKeys says once which of the unique indexes on the readable ids the migration left out.
func (f *Filler) checkKeys(ctx context.Context) error {
	missing, err := store.New(f.DB).ListMissingReadableKeys(ctx)
	if err == nil && len(missing) > 0 {
		f.Log.Warn("rows had one readable id twice when the schema was migrated, so unique indexes are missing; "+
			"the indexes on the UUIDs still hold", "indexes", missing)
	}
	return err
}

func (f *Filler) write(ctx context.Context, q *store.Queries, item, qualified string) (int64, error) {
	if qualified == "" {
		n, err := q.MarkItemUnknown(ctx, store.MarkItemUnknownParams{Item: item, At: f.now()})
		if n > 0 {
			f.Log.Info("qits-projects does not know an agent's work item; it gets no qualified id", "item", item, "agents", n)
		}
		return n, err
	}
	agents, err := q.FillWorkQualifiedID(ctx, store.FillWorkQualifiedIDParams{Item: item, QualifiedID: qualified})
	if err != nil {
		return 0, err
	}
	sessions, err := q.FillTokenEntityQualifiedID(ctx, store.FillTokenEntityQualifiedIDParams{Item: item, QualifiedID: qualified})
	return agents + sessions, err
}

// ask is the item's qualified id, "" when qits-projects does not know it. An answer is kept, for a row
// that was busy when it came.
func (f *Filler) ask(ctx context.Context, item string) (string, error) {
	if q, ok := f.known[item]; ok {
		return q, nil
	}
	ctx, cancel := context.WithTimeout(ctx, lookupLimit)
	defer cancel()
	w, found, err := f.Projects.WorkItem(ctx, item)
	q := strings.TrimSpace(w.QualifiedID)
	switch {
	case err != nil || !found:
		q = ""
	case workids.IsUUID(item) && w.ID != "" && !strings.EqualFold(w.ID, item): // it may be missing
		err = fmt.Errorf("qits-projects answered another work item for %s", item)
	case q == "" || workids.IsUUID(q):
		err = fmt.Errorf("qits-projects answered the work item %s without its qualified id", item)
	}
	if err != nil {
		return "", err
	}
	f.answers++
	if f.known == nil || len(f.known) >= maxKnown {
		f.known = map[string]string{}
	}
	f.known[item] = q
	return q, nil
}

// logAnswers logs once that qits-projects cannot be asked, and once that it can again. What fails while
// others are answered is logged by itself, once.
func (f *Filler) logAnswers() {
	if f.answers == 0 {
		for what, err := range f.failed {
			if !f.away {
				f.away = true
				f.Log.Info("qits-projects could not be asked for readable ids; tried again until it can", "asked", what, "error", err)
			}
		}
		return
	}
	if f.away {
		f.away = false
		f.Log.Info("qits-projects can be asked for readable ids again")
	}
	for what, err := range f.failed {
		if !f.told[what] {
			if f.told == nil {
				f.told = map[string]bool{}
			}
			f.told[what] = true
			f.Log.Warn("a readable id could not be asked for; tried again", "asked", what, "error", err)
		}
	}
}

// Count records how many rows of living things lack a readable id, by what they name, and logs it when
// it changed.
func (f *Filler) Count(ctx context.Context) ([]store.CountWithoutReadableIDRow, error) {
	rows, err := store.New(f.DB).CountWithoutReadableID(ctx)
	if err != nil {
		return nil, err
	}
	gauge, _ := otel.Meter("qits-workspaces-goservice/readableids").Int64Gauge(Metric, metric.WithUnit("{row}"),
		metric.WithDescription("Rows of living agents, claims, waits and workspaces without a readable id beside the UUID."))
	missing, unknown, counts := int64(0), int64(0), []any{}
	for _, r := range rows {
		record := func(state string, n int64) {
			gauge.Record(ctx, n, metric.WithAttributes(attribute.String("row", r.What), attribute.String("state", state)))
		}
		record("pending", r.Missing-r.Unknown)
		record("unknown", r.Unknown)
		missing, unknown = missing+r.Missing, unknown+r.Unknown
		counts = append(counts, r.What, r.Missing)
	}
	if said := fmt.Sprint(counts, unknown); said != f.counted {
		f.counted = said
		f.Log.Info("living rows without a readable id", append([]any{"missing", missing, "unknown", unknown}, counts...)...)
	}
	return rows, nil
}
