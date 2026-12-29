package lifecycle

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

type errLifecycleDB struct{ err error }

func (d errLifecycleDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, d.err
}
func (d errLifecycleDB) Query(context.Context, string, ...any) (pgx.Rows, error) { return nil, d.err }
func (d errLifecycleDB) QueryRow(context.Context, string, ...any) pgx.Row        { return nil }
func (d errLifecycleDB) Begin(context.Context) (pgx.Tx, error)                   { return nil, d.err }

func TestFailUnplaceableLogsInfoNotError(t *testing.T) {
	var buf bytes.Buffer
	s := &Service{
		DB:  errLifecycleDB{err: errors.New("tx unavailable")},
		Log: slog.New(slog.NewTextHandler(&buf, nil)),
	}
	_, _ = s.failUnplaceable(context.Background(), store.Workspace{ID: 12}, "", "qits-idp unavailable", nil, false)
	got := buf.String()
	if !strings.Contains(got, "level=INFO") || !strings.Contains(got, "a workspace cannot be placed on a target") {
		t.Fatalf("failUnplaceable should log INFO: %s", got)
	}
	if strings.Contains(got, "level=ERROR") || strings.Contains(got, "level=WARN") {
		t.Fatalf("failUnplaceable should not log ERROR or WARN: %s", got)
	}
}
