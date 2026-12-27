package transcripthost_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost/daemontest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/redact"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/transcripthost"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const session = "11111111-1111-1111-1111-111111111111"

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// repos is qits-projects naming every repository's project.
type repos struct {
	mu    sync.Mutex
	asked int
	down  bool
}

func (r *repos) Find(_ context.Context, id string) (lifecycle.Repository, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked++
	if r.down {
		return lifecycle.Repository{}, false, errors.New("connection refused")
	}
	return lifecycle.Repository{ID: id, ProjectSlug: "qits"}, true, nil
}

// FindWithProject is never asked: the usage names the project by its slug.
func (r *repos) FindWithProject(context.Context, string) (lifecycle.RepositoryWithProject, bool, error) {
	return lifecycle.RepositoryWithProject{}, false, errors.New("qits-projects was asked")
}

// twins names work items for people.
type twins struct{}

func (twins) WorkQualifiedID(_ context.Context, work string) string {
	return "qits-" + work[len(work)-4:]
}

// slot inserts a workspace row.
func slot(t *testing.T, db store.DBTX) int64 {
	t.Helper()
	w, err := store.New(db).InsertSlot(t.Context(), store.InsertSlotParams{RepositoryID: "repo-transcripts"})
	if err != nil {
		t.Fatal(err)
	}
	return w.ID
}

// agent inserts an agent placed on row, running command when not "".
func agent(t *testing.T, db store.DBTX, row int64, command string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	w, b := "w-"+id.String(), "ticket/w-"+id.String()
	if _, err := store.New(db).InsertAgent(t.Context(), store.InsertAgentParams{ID: id, RepositoryID: "repo-transcripts",
		WorkID: &w, WrapperBranch: &b, Harness: apigen.AgentHarnessClaude.String(), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	var cmd *string
	if command != "" {
		cmd = &command
	}
	if _, err := db.Exec(t.Context(), `update agent_worktree set workspace_id = $2, command_id = $3 where id = $1`, id, row, cmd); err != nil {
		t.Fatal(err)
	}
	return id
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func held(t *testing.T, s *transcripthost.Store, a uuid.UUID, file string) string {
	t.Helper()
	dir, err := s.AgentDir(a)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, file))
	return string(b)
}

type socketEnv struct {
	env    *testkit.Env
	store  *transcripthost.Store
	ingest *transcripthost.Ingest
}

// started is the whole service with an ingest listening on its daemon sockets (Java
// WorkspaceDaemonRegistryTranscriptTest).
func started(t *testing.T) *socketEnv {
	t.Helper()
	env := testkit.Start(t)
	st, err := transcripthost.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	in := transcripthost.NewIngest(transcripthost.Ingest{Queries: store.New(env.Deps.DB), Store: st,
		Daemons: env.Deps.Daemons.Registry, Log: quiet})
	env.Deps.Daemons.Registry.Listen(in)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { in.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return &socketEnv{env: env, store: st, ingest: in}
}

func (s *socketEnv) connect(t *testing.T, row int64) *daemontest.Daemon {
	t.Helper()
	d := &daemontest.Daemon{Base: s.env.URL, WorkspaceID: strconv.FormatInt(row, 10), Bearer: s.env.Idp.Mint(t, "qits:system")}
	d.Connect(t)
	helloAcked(t, d)
	return d
}

// helloAcked waits for the service's answer to the Hello: the daemon is registered then.
func helloAcked(t *testing.T, d *daemontest.Daemon) {
	t.Helper()
	if m, ok := d.Next(t).(daemonproto.Ack); !ok {
		t.Fatalf("the Hello was answered %#v", m)
	}
}

func chunk(agentID, command string, file string, offset int64, data string) daemonproto.TranscriptChunk {
	c := daemonproto.TranscriptChunk{SessionID: daemonproto.S(session), File: daemonproto.S(file), Offset: offset, Data: data}
	if agentID != "" {
		c.AgentID = daemonproto.S(agentID)
	}
	if command != "" {
		c.CommandID = daemonproto.S(command)
	}
	return c
}

func TestAChunkForTheWorkspacesOwnAgentIsStoredAndAMismatchIsAnsweredWithAResync(t *testing.T) {
	s := started(t)
	row := slot(t, s.env.Deps.DB)
	a := agent(t, s.env.Deps.DB, row, "")
	line := `{"type":"user","message":{"content":"go"}}` + "\n"
	d := s.connect(t, row)
	d.Send(t, chunk(a.String(), "cmd-1", "main", 0, line))
	eventually(t, "stored", func() bool { return held(t, s.store, a, session+".jsonl") == line })

	d.Send(t, chunk(a.String(), "cmd-1", "main", 0, line))
	want := daemonproto.TranscriptResync{SessionID: daemonproto.S(session), File: daemonproto.S("main"), Size: int64(len(line))}
	if got := d.Next(t); !resyncIs(got, want) {
		t.Fatalf("a duplicate: %#v", got)
	}
	d.Send(t, chunk(a.String(), "cmd-1", "main", int64(len(line))+100, "x\n"))
	if got := d.Next(t); !resyncIs(got, want) {
		t.Fatalf("a gap: %#v", got)
	}
	if got := held(t, s.store, a, session+".jsonl"); got != line {
		t.Fatalf("held %q", got)
	}
}

// The list has the numbers of a session as it comes in, without a read of what came before (qits-5544).
func TestTheIngestStoresTheNumbersOfASession(t *testing.T) {
	s := started(t)
	row := slot(t, s.env.Deps.DB)
	a := agent(t, s.env.Deps.DB, row, "")
	lines := strings.Repeat(`{"type":"user","message":{"content":"`+strings.Repeat("x", 900)+`"}}`+"\n", 100)
	d := s.connect(t, row)
	for _, file := range []string{"main", "subagents/agent-a1.jsonl"} {
		d.Send(t, chunk(a.String(), "cmd-1", file, 0, lines))
	}
	dir := filepath.Join(s.store.Root(), a.String())
	eventually(t, "counted", func() bool {
		for _, kept := range []string{"." + session + ".numbers", filepath.Join(session, "subagents", ".agent-a1.numbers")} {
			if raw, err := os.ReadFile(filepath.Join(dir, kept)); err != nil || !strings.Contains(string(raw), `"turns":100`) {
				return false
			}
		}
		return true
	})
}

// A token a tool printed is stored masked, at the source's length: the next chunk the daemon
// sends at its own offset is appended, with no resync (qits-4720).
func TestAChunkHoldingATokenIsStoredMaskedAtItsOwnLength(t *testing.T) {
	s := started(t)
	row := slot(t, s.env.Deps.DB)
	a := agent(t, s.env.Deps.DB, row, "")
	token := redact.Prefix + strings.Repeat("A", redact.BodyLen)
	first := `{"type":"user","toolUseResult":{"stdout":"QITS_TOKEN=` + token + `"}}` + "\n"
	second := `{"type":"assistant","message":{"content":"done"}}` + "\n"

	if r := s.ingest.Accept(t.Context(), row, chunk(a.String(), "", "main", 0, first)); r != nil {
		t.Fatalf("resynced: %#v", r)
	}
	masked := strings.Replace(first, token, redact.Mask, 1)
	if got := held(t, s.store, a, session+".jsonl"); got != masked || len(got) != len(first) {
		t.Fatalf("held %q", got)
	}
	if r := s.ingest.Accept(t.Context(), row, chunk(a.String(), "", "main", int64(len(first)), second)); r != nil {
		t.Fatalf("the next chunk was resynced: %#v", r)
	}
	if got := held(t, s.store, a, session+".jsonl"); got != masked+second {
		t.Fatalf("held %q", got)
	}
}

func resyncIs(m daemonproto.Message, want daemonproto.TranscriptResync) bool {
	r, ok := m.(daemonproto.TranscriptResync)
	return ok && daemonproto.V(r.SessionID) == daemonproto.V(want.SessionID) && daemonproto.V(r.File) == daemonproto.V(want.File) &&
		r.Size == want.Size
}

// A frame naming no agent is resolved by its command, among the workspace's own agents.
func TestAChunkNamingNoAgentIsResolvedByItsCommand(t *testing.T) {
	s := started(t)
	row := slot(t, s.env.Deps.DB)
	cmd := fmt.Sprintf("cmd-by-command-%d", row)
	a := agent(t, s.env.Deps.DB, row, cmd)
	line := `{"type":"user","message":{"content":"by command"}}` + "\n"
	d := s.connect(t, row)
	d.Send(t, chunk("", cmd, "main", 0, line))
	eventually(t, "stored", func() bool { return held(t, s.store, a, session+".jsonl") == line })
}

// A daemon ships only its own agents' sessions: another workspace's agent, by id or by command,
// is dropped and not answered.
func TestAChunkForAnotherWorkspacesAgentIsDropped(t *testing.T) {
	s := started(t)
	row, elsewhere := slot(t, s.env.Deps.DB), slot(t, s.env.Deps.DB)
	own := agent(t, s.env.Deps.DB, row, "")
	foreign := agent(t, s.env.Deps.DB, elsewhere, "cmd-foreign")
	line := `{"type":"user","message":{"content":"not yours"}}` + "\n"
	d := s.connect(t, row)
	d.Send(t, chunk(foreign.String(), "cmd-x", "main", 0, line))
	d.Send(t, chunk("", "cmd-foreign", "main", 0, line))
	d.Send(t, chunk("not-a-uuid", "", "main", 0, line))
	d.Send(t, chunk(uuid.NewString(), "", "main", 0, line))
	d.Send(t, chunk(own.String(), "cmd-own", "main", 0, line))
	eventually(t, "stored", func() bool { return held(t, s.store, own, session+".jsonl") == line })
	if got := held(t, s.store, foreign, session+".jsonl"); got != "" {
		t.Fatalf("another workspace's agent was written: %q", got)
	}
	if got := d.NextWithin(200 * time.Millisecond); got != nil {
		t.Fatalf("a dropped chunk was answered: %#v", got)
	}
}

// An address outside the grammar is dropped, never written and never answered.
func TestAChunkOutsideTheGrammarIsDropped(t *testing.T) {
	s := started(t)
	row := slot(t, s.env.Deps.DB)
	a := agent(t, s.env.Deps.DB, row, "")
	c := chunk(a.String(), "", "main", 0, "x\n")
	c.SessionID = daemonproto.S("../../etc")
	if r := s.ingest.Accept(t.Context(), row, c); r != nil {
		t.Fatalf("answered %#v", r)
	}
	c = chunk(a.String(), "", "../main", 0, "x\n")
	if r := s.ingest.Accept(t.Context(), row, c); r != nil {
		t.Fatalf("answered %#v", r)
	}
	dir, _ := s.store.AgentDir(a)
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("something was written: %v", err)
	}
}

// --- usage (TranscriptUsageIngestTest) -------------------------------------------------------

func assistantLine(id, model string, in, out, created, read int, at string) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":"%s","message":{"id":"%s","model":"%s","usage":`+
		`{"input_tokens":%d,"output_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d}}}`+"\n",
		at, id, model, in, out, created, read)
}

type usageEvent struct {
	AgentID, SessionID, Model, WorkID, WorkspaceID, ProjectID, WorkQualifiedID string
	Messages                                                                   int
	InputTokens, OutputTokens, CacheCreationTokens, CacheReadTokens            int64
}

func usages(t *testing.T, bus *testkit.Bus) ([]usageEvent, []time.Time) {
	t.Helper()
	var out []usageEvent
	var times []time.Time
	for _, e := range bus.Snapshot() {
		if e.Name != transcripthost.EventUsageRecorded {
			continue
		}
		raw, err := json.Marshal(e.Payload)
		if err != nil {
			t.Fatal(err)
		}
		var u usageEvent
		if err := json.Unmarshal(raw, &u); err != nil {
			t.Fatal(err)
		}
		out = append(out, u)
		times = append(times, e.OccurredAt)
	}
	return out, times
}

func TestTheSameChunkTwicePublishesOnce(t *testing.T) {
	db := testkit.Database(t)
	st, err := transcripthost.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bus := &testkit.Bus{}
	r := &repos{}
	in := transcripthost.NewIngest(transcripthost.Ingest{Queries: store.New(db), Store: st, Log: quiet,
		Usage: &transcripthost.Recorder{DB: db, Store: st, Bus: bus, Repositories: r, Log: quiet}})
	row := slot(t, db)
	a := agent(t, db, row, "")
	id := "msg_" + uuid.NewString()
	data := assistantLine(id, "claude-opus-5-5", 10, 20, 30, 40, "2026-11-25T10:00:00Z") +
		assistantLine(id, "claude-opus-5-5", 10, 20, 30, 40, "2026-11-25T10:00:01Z") +
		`{"type":"user","message":{"content":"go"}}` + "\n" +
		assistantLine("msg_"+uuid.NewString(), "claude-haiku-5", 1, 2, 0, 0, "2026-11-25T10:00:02Z")
	if r := in.Accept(t.Context(), row, chunk(a.String(), "cmd", "main", 0, data)); r != nil {
		t.Fatalf("resynced %#v", r)
	}
	if r := in.Accept(t.Context(), row, chunk(a.String(), "cmd", "main", 0, data)); r == nil || r.Size != int64(len(data)) {
		t.Fatalf("the duplicate: %#v", r)
	}
	events, times := usages(t, bus)
	if len(events) != 2 {
		t.Fatalf("%+v", events)
	}
	opus := events[0]
	want := usageEvent{AgentID: a.String(), SessionID: session, Model: "claude-opus-5-5", WorkID: "w-" + a.String(),
		WorkspaceID: strconv.FormatInt(row, 10), ProjectID: "qits",
		Messages: 1, InputTokens: 10, OutputTokens: 20, CacheCreationTokens: 30, CacheReadTokens: 40}
	if opus != want || !times[0].Equal(time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("%+v at %v", opus, times[0])
	}
	if events[1].Model != "claude-haiku-5" || events[1].Messages != 1 {
		t.Fatalf("%+v", events[1])
	}

	// A line split across two chunks counts once, in the chunk that ends it; a sidechain counts
	// like the main file.
	split := assistantLine("msg_"+uuid.NewString(), "claude-opus-5-5", 5, 6, 0, 0, "2026-11-25T10:01:00Z")
	at := int64(len(data))
	in.Accept(t.Context(), row, chunk(a.String(), "cmd", "main", at, split[:40]))
	in.Accept(t.Context(), row, chunk(a.String(), "cmd", "main", at+40, split[40:]))
	in.Accept(t.Context(), row, chunk(a.String(), "cmd", "subagents/agent-a1.jsonl", 0,
		assistantLine("msg_"+uuid.NewString(), "claude-haiku-5", 7, 8, 0, 0, "2026-11-25T10:02:00Z")))
	events, _ = usages(t, bus)
	if len(events) != 4 || events[2].InputTokens != 5 || events[3].InputTokens != 7 {
		t.Fatalf("%+v", events)
	}
	if r.asked != 1 {
		t.Fatalf("the project was asked %d times", r.asked)
	}
}

// The payload is Java's: its keys in order, a null left out, the twins when they can be had.
func TestTheUsageEventCarriesJavasPayload(t *testing.T) {
	db := testkit.Database(t)
	st, _ := transcripthost.NewStore(t.TempDir())
	bus := &testkit.Bus{}
	host := &repos{down: true}
	rec := &transcripthost.Recorder{DB: db, Store: st, Bus: bus, Repositories: host, Log: quiet,
		Now: func() time.Time { return time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC) }}
	row := slot(t, db)
	a := agent(t, db, row, "")
	ag, err := store.New(db).GetAgent(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	line := `{"type":"assistant","message":{"id":"msg_1","usage":{"output_tokens":3}}}` + "\n"
	if _, err := st.Append(a, session, "main", 0, line); err != nil {
		t.Fatal(err)
	}
	if n, err := rec.RecordAppended(t.Context(), ag, session, "main", 0, int64(len(line))); n != 1 || err != nil {
		t.Fatalf("%d %v", n, err)
	}
	raw, _ := json.Marshal(bus.Snapshot()[0].Payload)
	want := `{"agentId":"` + a.String() + `","workId":"w-` + a.String() + `","workspaceId":"` + strconv.FormatInt(row, 10) +
		`","sessionId":"` + session + `","messages":1,"inputTokens":0,"outputTokens":3,"cacheCreationTokens":0,"cacheReadTokens":0}`
	if string(raw) != want {
		t.Fatalf("%s\nwant\n%s", raw, want)
	}
	if !bus.Snapshot()[0].OccurredAt.Equal(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("a usage with no time is not stamped now")
	}
	rec.Twins = twins{}
	host.down = false // the failed lookup was not kept
	line2 := `{"type":"assistant","message":{"id":"msg_2","model":"m","usage":{}}}` + "\n"
	if _, err := st.Append(a, session, "main", int64(len(line)), line2); err != nil {
		t.Fatal(err)
	}
	if n, err := rec.RecordAppended(t.Context(), ag, session, "main", int64(len(line)), int64(len(line+line2))); n != 1 || err != nil {
		t.Fatalf("%d %v", n, err)
	}
	raw, _ = json.Marshal(bus.Snapshot()[1].Payload)
	if !strings.Contains(string(raw), `"projectId":"qits","projectSlug":"qits"`) || !strings.HasSuffix(string(raw), `"workQualifiedId":"qits-`+a.String()[32:]+`"}`) {
		t.Fatalf("%s", raw)
	}
	// Counted once: the whole file again publishes nothing.
	if n, _ := rec.RecordAppended(t.Context(), ag, session, "main", 0, int64(len(line+line2))); n != 0 {
		t.Fatalf("recounted: %d", n)
	}
}

// An Antigravity session's steps are announced per model, once: also when the file is sent again,
// and also when a sidechain has a step of the same index.
func TestAnAntigravitySessionsUsageIsAnnouncedOnce(t *testing.T) {
	db := testkit.Database(t)
	st, _ := transcripthost.NewStore(t.TempDir())
	bus := &testkit.Bus{}
	rec := &transcripthost.Recorder{DB: db, Store: st, Bus: bus, Repositories: &repos{}, Log: quiet}
	a := agent(t, db, slot(t, db), "")
	ag, err := store.New(db).GetAgent(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	step := func(index int, typ, model string) string {
		return fmt.Sprintf(`{"step_index":%d,"type":%q,"created_at":"2026-12-25T02:00:0%dZ",%s"input_tokens":10,"cache_read_tokens":100,"output_tokens":1}`+"\n",
			index, typ, index, model)
	}
	main := step(1, "PLANNER_RESPONSE", `"model":"gemini",`) + step(2, "PLANNER_RESPONSE", `"model":"gemini",`) + step(3, "CHECKPOINT", "")
	side := step(1, "PLANNER_RESPONSE", `"model":"gemini",`)
	const sidechain = "subagents/agent-c1.jsonl"
	for _, f := range []struct {
		file, data string
		events     int
	}{{"main", main, 2}, {sidechain, side, 1}} {
		if _, err := st.Append(a, session, f.file, 0, f.data); err != nil {
			t.Fatal(err)
		}
		for _, want := range []int{f.events, 0} {
			if n, err := rec.RecordAppended(t.Context(), ag, session, f.file, 0, int64(len(f.data))); n != want || err != nil {
				t.Fatalf("%s: %d events, want %d (%v)", f.file, n, want, err)
			}
		}
	}
	got := bus.Snapshot()
	if len(got) != 3 {
		t.Fatalf("%d events", len(got))
	}
	raw, _ := json.Marshal(got[0].Payload)
	if !strings.Contains(string(raw), `"model":"gemini","messages":2,"inputTokens":20,"outputTokens":2,"cacheCreationTokens":0,"cacheReadTokens":200`) ||
		!got[0].OccurredAt.Equal(time.Date(2026, 12, 25, 2, 0, 2, 0, time.UTC)) {
		t.Fatalf("%s at %s", raw, got[0].OccurredAt)
	}
}

// --- the session reads (AgentTranscriptsTest) ------------------------------------------------

func TestAnAgentsSessionsAreWhatItsDaemonShipped(t *testing.T) {
	db := testkit.Database(t)
	st, _ := transcripthost.NewStore(t.TempDir())
	reads := transcripthost.Reads{Queries: store.New(db), Store: st}
	row := slot(t, db)
	a, other := agent(t, db, row, ""), agent(t, db, row, "")
	if _, err := st.Append(a, session, "main", 0, `{"type":"user","timestamp":"2026-10-30T10:00:00Z","message":{"content":"go"}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	sessions, err := reads.AgentSessions(t.Context(), a)
	if err != nil || len(sessions) != 1 || sessions[0].SessionID != session || sessions[0].MessageCount != 1 {
		t.Fatalf("%+v %v", sessions, err)
	}
	if s, err := reads.AgentSessions(t.Context(), other); err != nil || len(s) != 0 {
		t.Fatalf("another agent: %+v %v", s, err)
	}
	archive, _ := reads.AgentArchive(t.Context(), other)
	if archive.Holds(session) {
		t.Fatal("another agent's session is served")
	}
	if _, err := reads.AgentSessions(t.Context(), uuid.New()); !errors.Is(err, transcripthost.ErrNoAgent) {
		t.Fatalf("an unknown agent: %v", err)
	}
	_, agents, err := reads.WorkspaceAgents(t.Context(), row)
	if err != nil || len(agents) != 2 {
		t.Fatalf("%+v %v", agents, err)
	}
	ws, err := reads.SessionsOf(t.Context(), agents)
	if err != nil || len(ws) != 1 {
		t.Fatalf("%+v %v", ws, err)
	}
	if _, err := reads.ArchiveHolding(agents, "never-shipped"); !errors.Is(err, transcripthost.ErrNoSession) {
		t.Fatal(err)
	}
	if _, _, err := reads.WorkspaceAgents(t.Context(), 9999); !errors.Is(err, transcripthost.ErrNoWorkspace) {
		t.Fatal(err)
	}
	// A workspace with no agents answers no sessions.
	_, none, err := reads.WorkspaceAgents(t.Context(), slot(t, db))
	if err != nil || len(none) != 0 {
		t.Fatalf("%+v %v", none, err)
	}
	if s, err := reads.SessionsOf(t.Context(), none); err != nil || s == nil || len(s) != 0 {
		t.Fatalf("%+v %v", s, err)
	}
}

// --- the restore (SessionRestoreTest) ----------------------------------------------------------

type uploads struct {
	mu     sync.Mutex
	chunks []transcripthost.SessionFilesChunk
	answer func(c transcripthost.SessionFilesChunk) int
}

func (u *uploads) upload(_ context.Context, c transcripthost.SessionFilesChunk) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.chunks = append(u.chunks, c)
	if u.answer != nil {
		return u.answer(c)
	}
	return http.StatusNoContent
}

func restoreStore(t *testing.T) (*transcripthost.Store, uuid.UUID) {
	t.Helper()
	st, _ := transcripthost.NewStore(t.TempDir())
	a := uuid.New()
	for _, f := range []struct{ file, data string }{
		{"subagents/agent-b.jsonl", "bbbbbbbbbb\n"}, {"main", "main line one\nmain line two\n"}, {"subagents/agent-a.jsonl", "a\n"},
	} {
		if _, err := st.Append(a, session, f.file, 0, f.data); err != nil {
			t.Fatal(err)
		}
	}
	return st, a
}

func TestASessionTheStoreHoldsIsRestorableAndNoOtherIs(t *testing.T) {
	st, a := restoreStore(t)
	if !transcripthost.Holds(st, a.String(), session) {
		t.Fatal("a held session is not restorable")
	}
	for _, c := range []struct{ agent, session string }{
		{a.String(), "22222222-2222-2222-2222-222222222222"}, {a.String(), ""}, {a.String(), "../x"},
		{"not-a-uuid", session}, {uuid.NewString(), session},
	} {
		if transcripthost.Holds(st, c.agent, c.session) {
			t.Errorf("%+v is restorable", c)
		}
	}
	if transcripthost.Holds(nil, a.String(), session) {
		t.Error("no store holds something")
	}
}

func TestEveryHeldFileGoesBackInContiguousChunksTheMainFileLast(t *testing.T) {
	st, a := restoreStore(t)
	u := &uploads{}
	out := transcripthost.Restore(t.Context(), st, a.String(), session, u.upload, 4)
	if out.Result != transcripthost.Restored || out.Detail != "3 file(s), 41 bytes" {
		t.Fatalf("%+v", out)
	}
	var order []string
	bytesOf := map[string]string{}
	next := map[string]int64{}
	for _, c := range u.chunks {
		if c.SessionID != session || c.Offset != next[c.File] || len(c.Data) > 4 {
			t.Fatalf("chunk %+v", c)
		}
		next[c.File] += int64(len(c.Data))
		bytesOf[c.File] += c.Data
		if len(order) == 0 || order[len(order)-1] != c.File {
			order = append(order, c.File)
		}
	}
	if !slices.Equal(order, []string{"subagents/agent-a.jsonl", "subagents/agent-b.jsonl", "main"}) {
		t.Fatalf("order %v", order)
	}
	if bytesOf["main"] != "main line one\nmain line two\n" || !u.chunks[len(u.chunks)-1].Last {
		t.Fatalf("%+v", bytesOf)
	}
	for i, c := range u.chunks[:len(u.chunks)-1] {
		if c.Last != (u.chunks[i+1].File != c.File) {
			t.Fatalf("chunk %d's last is %v", i, c.Last)
		}
	}
}

func TestAChunkTheDaemonRefusesStopsTheRestoreBeforeTheMainFile(t *testing.T) {
	st, a := restoreStore(t)
	u := &uploads{answer: func(c transcripthost.SessionFilesChunk) int {
		if c.File == "subagents/agent-b.jsonl" {
			return http.StatusBadRequest
		}
		return http.StatusOK
	}}
	out := transcripthost.Restore(t.Context(), st, a.String(), session, u.upload, 1<<20)
	if out.Result != transcripthost.RestoreFailed || out.Detail != "the daemon answered 400 to subagents/agent-b.jsonl at 0" {
		t.Fatalf("%+v", out)
	}
	for _, c := range u.chunks {
		if c.File == "main" {
			t.Fatal("the main file went after a refusal")
		}
	}
}

func TestADaemonThatDoesNotAnswerFailsTheRestore(t *testing.T) {
	st, a := restoreStore(t)
	out := transcripthost.Restore(t.Context(), st, a.String(), session,
		func(context.Context, transcripthost.SessionFilesChunk) int { return -1 }, 1<<20)
	if out.Result != transcripthost.RestoreFailed || !strings.Contains(out.Detail, "answered nothing") {
		t.Fatalf("%+v", out)
	}
}

func TestASessionTheStoreDoesNotHoldSendsNothing(t *testing.T) {
	st, a := restoreStore(t)
	u := &uploads{}
	out := transcripthost.Restore(t.Context(), st, a.String(), "22222222-2222-2222-2222-222222222222", u.upload, 1<<20)
	if out.Result != transcripthost.NoCopy || len(u.chunks) != 0 {
		t.Fatalf("%+v", out)
	}
	if out := transcripthost.Restore(t.Context(), st, a.String(), "../escape", u.upload, 1<<20); out.Result != transcripthost.RestoreFailed ||
		len(u.chunks) != 0 {
		t.Fatalf("%+v", out)
	}
}

// DaemonUpload posts each chunk to the daemon's session-files API through its tunnel.
func TestDaemonUploadPostsToTheSessionFilesAPI(t *testing.T) {
	env := testkit.Start(t)
	row := slot(t, env.Deps.DB)
	st, a := restoreStore(t)
	var mu sync.Mutex
	var got []string
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var c transcripthost.SessionFilesChunk
		_ = json.NewDecoder(r.Body).Decode(&c)
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.Path+" "+c.File)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	d := &daemontest.Daemon{Base: env.URL, WorkspaceID: strconv.FormatInt(row, 10), Bearer: env.Idp.Mint(t, "qits:system"), API: api}
	d.Connect(t)
	helloAcked(t, d)
	out := transcripthost.Restore(t.Context(), st, a.String(), session, transcripthost.DaemonUpload(env.Deps.Daemons.Client, row, a), 1<<20)
	if out.Result != transcripthost.Restored {
		t.Fatalf("%+v", out)
	}
	path := "POST /workspaces/container/" + strconv.FormatInt(row, 10) + "/" + daemonhost.AgentPath(a, daemonhost.VerbSessionFiles)
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 3 || got[2] != path+" main" {
		t.Fatalf("%q", got)
	}
}

// A chunk the daemon answered 2xx is written, also when the answer's body breaks off (qits-4372).
func TestAnUnreadChunkAnswerDoesNotFailTheRestore(t *testing.T) {
	env := testkit.Start(t)
	row := slot(t, env.Deps.DB)
	st, a := restoreStore(t)
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
	})
	d := &daemontest.Daemon{Base: env.URL, WorkspaceID: strconv.FormatInt(row, 10), Bearer: env.Idp.Mint(t, "qits:system"), API: api}
	d.Connect(t)
	helloAcked(t, d)
	out := transcripthost.Restore(t.Context(), st, a.String(), session, transcripthost.DaemonUpload(env.Deps.Daemons.Client, row, a), 1<<20)
	if out.Result != transcripthost.Restored {
		t.Fatalf("%+v", out)
	}
}
