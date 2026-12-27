package transcripthost

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Ported from the Java ClaudeTranscriptArchiveTest and the read-back cases of TranscriptStoreTest.

func archiveDir(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "agent-a")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	return root, dir
}

func textLine(typ, at, text string) string {
	return `{"type":"` + typ + `","timestamp":"` + at + `","message":{"content":[{"type":"text","text":"` + text + `"}]}}`
}

func writeLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
}

func writeSession(t *testing.T, dir, id string, lines ...string) {
	writeLines(t, filepath.Join(dir, id+".jsonl"), lines...)
}

func writeSidechain(t *testing.T, dir, session, id string, meta string, lines ...string) {
	t.Helper()
	sub := filepath.Join(dir, session, "subagents")
	writeLines(t, filepath.Join(sub, "agent-"+id+".jsonl"), lines...)
	if meta != "" {
		if err := os.WriteFile(filepath.Join(sub, "agent-"+id+".meta.json"), []byte(meta), 0o640); err != nil {
			t.Fatal(err)
		}
	}
}

func transcriptOf(a Archive, id string) ([]string, error) {
	var lines []string
	err := a.Lines(id, func(l string) error { lines = append(lines, l); return nil })
	return lines, err
}

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestASessionInTheDirectoryIsListed(t *testing.T) {
	_, dir := archiveDir(t)
	writeSession(t, dir, "11111111-1111-1111-1111-111111111111",
		textLine("user", "2026-09-20T11:00:00Z", "do the thing"), textLine("assistant", "2026-09-20T11:00:05Z", "done"))
	sessions := sessionsOf(ArchiveOf(dir))
	if len(sessions) != 1 {
		t.Fatalf("%+v", sessions)
	}
	s := sessions[0]
	if s.SessionID != "11111111-1111-1111-1111-111111111111" || !s.StartedAt.Equal(at("2026-09-20T11:00:00Z")) ||
		!s.EndedAt.Equal(at("2026-09-20T11:00:05Z")) || s.MessageCount != 2 || s.Subagents == nil {
		t.Fatalf("%+v", s)
	}
}

func TestAMissingDirectoryIsEmptyAndRefusesATranscript(t *testing.T) {
	_, dir := archiveDir(t)
	absent := ArchiveOf(filepath.Join(dir, "never-shipped"))
	if s := sessionsOf(absent); s == nil || len(s) != 0 {
		t.Fatalf("%+v", s)
	}
	if _, err := transcriptOf(absent, "any-session-at-all"); !errors.Is(err, ErrNoSession) {
		t.Fatal(err)
	}
	if len(sessionsOf(ArchiveOf(dir))) != 0 {
		t.Fatal("an empty directory lists sessions")
	}
}

// A requested id is matched against the directory, never joined onto a path.
func TestASessionIDTheDirectoryDoesNotListIsRefused(t *testing.T) {
	root, dir := archiveDir(t)
	writeSession(t, filepath.Join(root, "agent-b"), "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb",
		textLine("user", "2026-09-20T12:00:00Z", "somebody else's"))
	for _, id := range []string{"../agent-b/bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", "../../../.credentials", "no-such-thing", ""} {
		if _, err := transcriptOf(ArchiveOf(dir), id); !errors.Is(err, ErrNoSession) {
			t.Errorf("%q: %v", id, err)
		}
	}
}

func TestAListedSessionIsServedVerbatim(t *testing.T) {
	_, dir := archiveDir(t)
	id := "12121212-1212-1212-1212-121212121212"
	first, second := textLine("user", "2026-09-20T12:00:00Z", "read it back"), textLine("assistant", "2026-09-20T12:00:01Z", "read")
	writeSession(t, dir, id, first, "   ", second)
	lines, err := transcriptOf(ArchiveOf(dir), id)
	if err != nil || !slices.Equal(lines, []string{first, second}) {
		t.Fatalf("%q %v", lines, err)
	}
}

func indexOfMarker(lines []string, id string) int {
	for i, l := range lines {
		if strings.Contains(l, "qits_agent_meta") && strings.Contains(l, `"`+id+`"`) {
			return i
		}
	}
	return -1
}

func TestEachSidechainIsIntroducedByItsMarkerLine(t *testing.T) {
	_, dir := archiveDir(t)
	id := "cccccccc-cccc-cccc-cccc-cccccccccccc"
	writeSession(t, dir, id, textLine("user", "2026-09-20T12:00:00Z", "spawn some agents"))
	writeSidechain(t, dir, id, "a1", `{"agentType":"Explore","description":"find the thing","toolUseId":"toolu_a1"}`,
		textLine("assistant", "2026-09-20T12:00:01Z", "found it"))
	writeSidechain(t, dir, id, "a2", `{"agentType":"claude","description":"do the other thing","toolUseId":"toolu_a2"}`,
		textLine("assistant", "2026-09-20T12:00:02Z", "did it"))
	lines, err := transcriptOf(ArchiveOf(dir), id)
	if err != nil {
		t.Fatal(err)
	}
	first, second := indexOfMarker(lines, "a1"), indexOfMarker(lines, "a2")
	if first <= 0 || second <= first || !strings.Contains(lines[first+1], "found it") || !strings.Contains(lines[second+1], "did it") {
		t.Fatalf("%q", lines)
	}
	want := `{"type":"qits_agent_meta","agentId":"a1","agentType":"Explore","description":"find the thing","toolUseId":"toolu_a1"}`
	if lines[first] != want {
		t.Fatalf("marker %s", lines[first])
	}
}

// An absent anchor or label is left out of the marker, never written as null.
func TestAnAbsentAnchorIsOmittedRatherThanEmittedAsNull(t *testing.T) {
	_, dir := archiveDir(t)
	id := "2b2b2b2b-2b2b-2b2b-2b2b-2b2b2b2b2b2b"
	writeSession(t, dir, id, textLine("user", "2026-09-20T12:00:00Z", "go"))
	writeSidechain(t, dir, id, "a1", "", textLine("assistant", "2026-09-20T12:00:01Z", "no sidecar at all"))
	lines, _ := transcriptOf(ArchiveOf(dir), id)
	if m := lines[indexOfMarker(lines, "a1")]; m != `{"type":"qits_agent_meta","agentId":"a1"}` {
		t.Fatalf("marker %s", m)
	}
}

func TestASubagentsLabelsRideTheListing(t *testing.T) {
	_, dir := archiveDir(t)
	id := "dddddddd-dddd-dddd-dddd-dddddddddddd"
	writeSession(t, dir, id, textLine("user", "2026-09-20T12:00:00Z", "go"))
	writeSidechain(t, dir, id, "a1", `{"agentType":"Explore","description":"sweep the repo"}`,
		textLine("assistant", "2026-09-20T12:00:01Z", "swept"))
	subs := sessionsOf(ArchiveOf(dir))[0].Subagents
	if len(subs) != 1 || subs[0].AgentID != "a1" || *subs[0].AgentType != "Explore" || *subs[0].Description != "sweep the repo" ||
		subs[0].MessageCount != 1 {
		t.Fatalf("%+v", subs)
	}
}

func TestAMissingOrNullSubagentMetaGivesNullLabels(t *testing.T) {
	_, dir := archiveDir(t)
	id := "eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee"
	writeSession(t, dir, id, textLine("user", "2026-09-20T12:00:00Z", "go"))
	writeSidechain(t, dir, id, "a1", "", textLine("assistant", "2026-09-20T12:00:01Z", "one"))
	writeSidechain(t, dir, id, "a2", `{"agentType":null,"description":null}`, textLine("assistant", "2026-09-20T12:00:02Z", "two"))
	writeSidechain(t, dir, id, "a3", `["not an object"]`, textLine("assistant", "2026-09-20T12:00:03Z", "three"))
	subs := sessionsOf(ArchiveOf(dir))[0].Subagents
	if len(subs) != 3 {
		t.Fatalf("%+v", subs)
	}
	for _, s := range subs {
		if s.AgentType != nil || s.Description != nil {
			t.Fatalf("%+v", s)
		}
	}
}

// Agent-written labels are clamped as the library clamps them, in UTF-16 units.
func TestLabelsAreClamped(t *testing.T) {
	_, dir := archiveDir(t)
	id := "3c3c3c3c-3c3c-3c3c-3c3c-3c3c3c3c3c3c"
	writeSession(t, dir, id, textLine("user", "2026-09-20T12:00:00Z", "go"))
	writeSidechain(t, dir, id, "a1", `{"agentType":"`+strings.Repeat("😀", 200)+`","description":`+"12"+`}`,
		textLine("assistant", "2026-09-20T12:00:01Z", "x"))
	s := sessionsOf(ArchiveOf(dir))[0].Subagents[0]
	if got := []rune(*s.AgentType); len(got) != 127 {
		t.Fatalf("%d characters", len(got))
	}
	if *s.Description != "12" {
		t.Fatalf("a number label: %q", *s.Description)
	}
}

func TestTheMessageCountCountsTurnsAndNotLines(t *testing.T) {
	_, dir := archiveDir(t)
	writeSession(t, dir, "ffffffff-ffff-ffff-ffff-ffffffffffff",
		textLine("user", "2026-09-20T12:00:00Z", "a real turn"),
		`{"type":"user","timestamp":"2026-09-20T12:00:01Z","message":{"content":[{"type":"tool_result","content":"…"}]}}`,
		`{"type":"user","isMeta":true,"timestamp":"2026-09-20T12:00:02Z","message":{"content":[{"type":"text","text":"system reminder"}]}}`,
		`{"type":"summary","timestamp":"2026-09-20T12:00:03Z","summary":"a title"}`,
		textLine("assistant", "2026-09-20T12:00:04Z", "the answer"))
	s := sessionsOf(ArchiveOf(dir))[0]
	if s.MessageCount != 2 || !s.EndedAt.Equal(at("2026-09-20T12:00:04Z")) {
		t.Fatalf("%+v", s)
	}
}

func TestATruncatedFinalLineDoesNotLoseTheSession(t *testing.T) {
	_, dir := archiveDir(t)
	writeSession(t, dir, "0a0a0a0a-0a0a-0a0a-0a0a-0a0a0a0a0a0a",
		textLine("user", "2026-09-20T12:00:00Z", "the turn that landed"), `{"type":"assistant","timestamp":"2026-09-20T12:00:0`)
	s := sessionsOf(ArchiveOf(dir))
	if len(s) != 1 || s[0].MessageCount != 1 || !s[0].EndedAt.Equal(at("2026-09-20T12:00:00Z")) {
		t.Fatalf("%+v", s)
	}
}

func TestSessionsAreOldestFirst(t *testing.T) {
	_, dir := archiveDir(t)
	writeSession(t, dir, "0b0b0b0b-0b0b-0b0b-0b0b-0b0b0b0b0b0b", textLine("user", "2026-09-20T15:00:00Z", "later"))
	writeSession(t, dir, "0c0c0c0c-0c0c-0c0c-0c0c-0c0c0c0c0c0c", textLine("user", "2026-09-20T11:00:00Z", "earlier"))
	writeSession(t, dir, "0a0a0a0a-0a0a-0a0a-0a0a-0a0a0a0a0a0a", `{"type":"summary"}`)
	var ids []string
	for _, s := range sessionsOf(ArchiveOf(dir)) {
		ids = append(ids, s.SessionID)
	}
	want := []string{"0c0c0c0c-0c0c-0c0c-0c0c-0c0c0c0c0c0c", "0b0b0b0b-0b0b-0b0b-0b0b-0b0b0b0b0b0b", "0a0a0a0a-0a0a-0a0a-0a0a-0a0a0a0a0a0a"}
	if !slices.Equal(ids, want) {
		t.Fatalf("%v", ids)
	}
}

// What the store holds reads back through the archive: the span and turns, then the main lines
// and each sidechain behind its marker (TranscriptStoreTest).
func TestStoredSessionsReadBackThroughTheArchive(t *testing.T) {
	s, _ := newStore(t)
	older := "22222222-2222-2222-2222-222222222222"
	mustAppend(t, s, older, "main", 0, turn("user", "2026-10-29T09:00:00Z", "yesterday"))
	main := `{"type":"queue-operation","timestamp":"2026-10-30T10:00:00Z"}` + "\n" +
		turn("user", "2026-10-30T10:00:01Z", "go") + turn("assistant", "2026-10-30T10:00:09Z", "done")
	mustAppend(t, s, session, "main", 0, main)
	mustAppend(t, s, session, "subagents/agent-a1.jsonl", 0, turn("assistant", "2026-10-30T10:00:01Z", "one"))
	mustAppend(t, s, session, "subagents/agent-a2.jsonl", 0, turn("assistant", "2026-10-30T10:00:02Z", "two"))
	dir, err := s.AgentDir(agent)
	if err != nil {
		t.Fatal(err)
	}
	sessions := sessionsOf(ArchiveOf(dir))
	if len(sessions) != 2 || sessions[0].SessionID != older || sessions[1].SessionID != session {
		t.Fatalf("%+v", sessions)
	}
	if x := sessions[1]; !x.StartedAt.Equal(at("2026-10-30T10:00:00Z")) || !x.EndedAt.Equal(at("2026-10-30T10:00:09Z")) ||
		x.MessageCount != 2 || len(x.Subagents) != 2 {
		t.Fatalf("%+v", x)
	}
	lines, err := transcriptOf(ArchiveOf(dir), session)
	if err != nil || len(lines) != 7 || lines[3] != `{"type":"qits_agent_meta","agentId":"a1"}` ||
		!strings.Contains(lines[4], `"one"`) || lines[5] != `{"type":"qits_agent_meta","agentId":"a2"}` {
		t.Fatalf("%q %v", lines, err)
	}
	other, _ := s.AgentDir(agentOther)
	if len(sessionsOf(ArchiveOf(other))) != 0 {
		t.Fatal("another agent's directory lists this agent's sessions")
	}
	if _, err := transcriptOf(ArchiveOf(dir), "../"+agent.String()+"/"+session); !errors.Is(err, ErrNoSession) {
		t.Fatal(err)
	}
}
