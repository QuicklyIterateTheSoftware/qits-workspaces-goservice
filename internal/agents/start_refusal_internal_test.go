package agents

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

type stubDaemon struct {
	live   bool
	status int
	body   string
	calls  int
}

func (d *stubDaemon) Live(int64) bool { return d.live }

func (d *stubDaemon) Do(context.Context, int64, daemonhost.Request) (*daemonhost.Answer, error) {
	d.calls++
	return &daemonhost.Answer{Status: d.status, Body: []byte(d.body)}, nil
}

type noopDB struct{}

func (noopDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (noopDB) Query(context.Context, string, ...any) (pgx.Rows, error) { return nil, errors.New("stub") }
func (noopDB) QueryRow(context.Context, string, ...any) pgx.Row        { return nil }
func (noopDB) Begin(context.Context) (pgx.Tx, error)                   { return nil, errors.New("stub") }

func TestStartOnDaemon503IsInfoAndNon503IsActionableWarn(t *testing.T) {
	ctx := context.Background()
	var buf bytes.Buffer
	d := &stubDaemon{live: true, status: http.StatusServiceUnavailable, body: "Agents are not available yet"}
	s := &Service{
		Daemon: d,
		Log:    slog.New(slog.NewTextHandler(&buf, nil)),
	}
	req := StartRequest{AgentID: uuid.NewString()}

	// 503 while provisioning / stopping -> INFO + outcomeUnreachable, no WARN.
	st := s.startOnDaemon(ctx, 42, req)
	if st.outcome != outcomeUnreachable {
		t.Fatalf("503 outcome = %v, want outcomeUnreachable", st.outcome)
	}
	if got := buf.String(); !strings.Contains(got, "level=INFO") || !strings.Contains(got, "a daemon refused to start an agent") || strings.Contains(got, "level=WARN") {
		t.Fatalf("503 log: %s", got)
	}
	buf.Reset()

	// Non-503 (e.g. 500 or 400) -> actionable WARN.
	d.status, d.body = http.StatusInternalServerError, "bad harness config"
	st = s.startOnDaemon(ctx, 42, req)
	if st.outcome != outcomeUnreachable {
		t.Fatalf("500 outcome = %v, want outcomeUnreachable", st.outcome)
	}
	if got := buf.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "a daemon refused to start an agent; check the workspace daemon log and agent configuration") {
		t.Fatalf("500 log: %s", got)
	}
	buf.Reset()

	d.status, d.body = http.StatusBadRequest, "invalid prompt"
	st = s.startOnDaemon(ctx, 42, req)
	if st.outcome != outcomeRefused {
		t.Fatalf("400 outcome = %v, want outcomeRefused", st.outcome)
	}
	if got := buf.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "a daemon refused to start an agent; check the workspace daemon log and agent configuration") {
		t.Fatalf("400 log: %s", got)
	}
}

func TestRecordRefusalLogsInfo(t *testing.T) {
	var buf bytes.Buffer
	s := New(&Service{
		DB:  noopDB{},
		Log: slog.New(slog.NewTextHandler(&buf, nil)),
	})
	a := store.AgentWorktree{ID: uuid.New()}
	s.recordRefusal(context.Background(), 7, a, "waiting for slot")
	got := buf.String()
	if !strings.Contains(got, "level=INFO") || !strings.Contains(got, "a workspace refused to start an agent") {
		t.Fatalf("recordRefusal should log INFO: %s", got)
	}
	for _, line := range strings.Split(strings.TrimSpace(got), "\n") {
		if strings.Contains(line, "a workspace refused to start an agent") && strings.Contains(line, "level=WARN") {
			t.Fatalf("recordRefusal logged WARN: %s", line)
		}
	}
}

func TestProjectStatementSkippedRemainsWarn(t *testing.T) {
	var buf bytes.Buffer
	s := &Service{Log: slog.New(slog.NewTextHandler(&buf, nil))}
	s.skipped(ProjectAgents{ProjectSlug: "qits"}, ProjectAgent{Name: "worker-1"}, errors.New("bad token"))
	if got := buf.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "an agent of a project's statement was skipped") {
		t.Fatalf("kept WARN must remain WARN: %s", got)
	}
}
