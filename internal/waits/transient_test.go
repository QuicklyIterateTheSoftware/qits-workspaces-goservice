package waits

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-eventstream-golib"
)

type stubWaitDB struct {
	beginErr error
	queryErr error
}

func (d *stubWaitDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (d *stubWaitDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	if d.queryErr != nil {
		return nil, d.queryErr
	}
	return emptyRows{}, nil
}

func (d *stubWaitDB) QueryRow(context.Context, string, ...any) pgx.Row {
	return nil
}

func (d *stubWaitDB) Begin(context.Context) (pgx.Tx, error) {
	if d.beginErr != nil {
		return nil, d.beginErr
	}
	return &emptyTx{}, nil
}

type emptyRows struct{ pgx.Rows }

func (emptyRows) Close()                                       {}
func (emptyRows) Err() error                                   { return nil }
func (emptyRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (emptyRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (emptyRows) Next() bool                                   { return false }
func (emptyRows) Scan(...any) error                            { return nil }
func (emptyRows) Values() ([]any, error)                       { return nil, nil }
func (emptyRows) RawValues() [][]byte                          { return nil }
func (emptyRows) Conn() *pgx.Conn                              { return nil }

type emptyTx struct{ pgx.Tx }

func (*emptyTx) Query(context.Context, string, ...any) (pgx.Rows, error) { return emptyRows{}, nil }
func (*emptyTx) Commit(context.Context) error                            { return nil }
func (*emptyTx) Rollback(context.Context) error                          { return nil }

type noopBus struct{}

func (noopBus) Publish(context.Context, eventstream.Event) (string, error) { return "id", nil }

type noopResolver struct{}

func (noopResolver) Resolve(context.Context, string, string) (*Resolved, error) {
	return nil, nil
}
func (noopResolver) ResolveBranch(context.Context, string, string) (*Resolved, error) {
	return nil, nil
}

func TestWaitSweepAndLookupsGraceGated(t *testing.T) {
	t0 := time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)
	now := t0
	var buf bytes.Buffer
	db := &stubWaitDB{beginErr: errors.New("db down"), queryErr: errors.New("db down")}
	s := New(&Service{
		DB:       db,
		Bus:      noopBus{},
		Resolver: noopResolver{},
		Log:      slog.New(slog.NewTextHandler(&buf, nil)),
		Now:      func() time.Time { return now },
	})
	ctx := context.Background()

	// 1. Shutdown context stays INFO even past 90s.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	s.announceUnannounced(cancelledCtx)
	now = t0.Add(2 * time.Minute)
	s.announceUnannounced(cancelledCtx)
	if got := buf.String(); strings.Contains(got, "level=WARN") || !strings.Contains(got, "level=INFO") {
		t.Fatalf("shutdown should stay INFO: %s", got)
	}
	buf.Reset()

	// 2. Sweep: INFO < 90s, actionable WARN once at >= 90s, no duplicate WARN, reset on recovery.
	now = t0
	s.Sweep(ctx)
	if got := buf.String(); !strings.Contains(got, "level=INFO") || !strings.Contains(got, "the declared-wait sweep failed") || strings.Contains(got, "level=WARN") {
		t.Fatalf("sweep t=0: %s", got)
	}
	buf.Reset()

	now = t0.Add(89 * time.Second)
	s.Sweep(ctx)
	if got := buf.String(); strings.Contains(got, "level=WARN") {
		t.Fatalf("sweep t=89s should not warn: %s", got)
	}
	buf.Reset()

	now = t0.Add(90 * time.Second)
	s.Sweep(ctx)
	if got := buf.String(); !strings.Contains(got, "level=WARN") ||
		!strings.Contains(got, "the declared-wait sweep has been failing; check the workspaces database") ||
		!strings.Contains(got, "the unannounced wait closes have not been readable from PostgreSQL; check the workspaces database") {
		t.Fatalf("sweep t=90s should escalate both sweep and unannounced to WARN: %s", got)
	}
	buf.Reset()

	// Next tick during same outage: no second WARN.
	now = t0.Add(100 * time.Second)
	s.Sweep(ctx)
	if got := buf.String(); strings.Contains(got, "level=WARN") {
		t.Fatalf("sweep t=100s should not re-warn: %s", got)
	}
	buf.Reset()

	// Recovery resets the tracker; new outage starts at INFO again.
	db.beginErr, db.queryErr = nil, nil
	s.Sweep(ctx)
	buf.Reset()
	db.beginErr, db.queryErr = errors.New("db down again"), errors.New("db down again")
	now = t0.Add(110 * time.Second)
	s.Sweep(ctx)
	if got := buf.String(); strings.Contains(got, "level=WARN") || !strings.Contains(got, "level=INFO") {
		t.Fatalf("sweep new outage t=0: %s", got)
	}
	buf.Reset()

	// 3. resolveUnresolved: INFO < 90s, actionable WARN once at >= 90s, reset on recovery.
	now = t0
	s.ResolveUnresolved(ctx)
	if got := buf.String(); !strings.Contains(got, "level=INFO") || !strings.Contains(got, "the waits due a lookup could not be read") || strings.Contains(got, "level=WARN") {
		t.Fatalf("resolve t=0: %s", got)
	}
	buf.Reset()

	now = t0.Add(90 * time.Second)
	s.ResolveUnresolved(ctx)
	if got := buf.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "the waits due a lookup have not been readable from PostgreSQL; check the workspaces database") {
		t.Fatalf("resolve t=90s: %s", got)
	}
	buf.Reset()

	now = t0.Add(95 * time.Second)
	s.ResolveUnresolved(ctx)
	if got := buf.String(); strings.Contains(got, "level=WARN") {
		t.Fatalf("resolve t=95s should not re-warn: %s", got)
	}
	buf.Reset()

	db.queryErr = nil
	s.ResolveUnresolved(ctx)
	db.queryErr = errors.New("db down again")
	now = t0.Add(100 * time.Second)
	s.ResolveUnresolved(ctx)
	if got := buf.String(); strings.Contains(got, "level=WARN") || !strings.Contains(got, "level=INFO") {
		t.Fatalf("resolve new outage t=0: %s", got)
	}
}
