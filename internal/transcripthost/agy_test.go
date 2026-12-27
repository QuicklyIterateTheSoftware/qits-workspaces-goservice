package transcripthost

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

const agySession = "a9c31c04-ca82-4150-b570-5e724ad0a0c6"

// agyTranscript is a session as agy 1.6 writes it, shortened.
var agyTranscript = []string{
	`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-25T02:00:39Z","content":"<USER_REQUEST>\nfix it\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-12-25T02:00:39Z.\n</ADDITIONAL_METADATA>\n<USER_REQUEST>\nand test it\n</USER_REQUEST>"}`,
	`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-25T02:00:40Z","model":"gemini-4-neon-high","input_tokens":20209,"cache_read_tokens":0,"output_tokens":112,"thinking":"Two calls.","tool_calls":[{"name":"run_command","args":{"CommandLine":"\"go test ./...\"","WaitMsBeforeAsync":"5000"}},{"name":"read_file","args":{"Path":"\"/a\""}}]}`,
	`{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","exit_code":1,"created_at":"2026-12-25T02:00:41Z","content":"FAIL"}`,
	`{"step_index":3,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-25T02:00:42Z","error":"file does not exist"}`,
	`{"step_index":4,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-25T02:00:43Z","content":"a notice"}`,
	`{"step_index":5,"source":"SYSTEM","type":"CHECKPOINT","status":"DONE","created_at":"2026-12-25T02:00:44Z","input_tokens":1,"cache_read_tokens":2,"output_tokens":3,"content":"# Resuming"}`,
	`{"step_index":6,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-25T02:00:45Z","model":"gemini-4-neon-high","input_tokens":1,"cache_read_tokens":2,"output_tokens":3,"content":"Done."}`,
}

func TestAnAntigravitySessionIsListedWithItsSpanAndTurns(t *testing.T) {
	_, dir := archiveDir(t)
	writeSession(t, dir, agySession, agyTranscript...)
	s := sessionsOf(ArchiveOf(dir))
	if len(s) != 1 || s[0].MessageCount != 2 || s[0].StartedAt == nil || !s[0].StartedAt.Equal(at("2026-12-25T02:00:39Z")) ||
		s[0].EndedAt == nil || !s[0].EndedAt.Equal(at("2026-12-25T02:00:45Z")) {
		t.Fatalf("%+v", s)
	}
}

type readEnvelope struct {
	Type, UUID, SessionID, Timestamp string
	IsSidechain                      bool
	Message                          struct {
		Role    string
		Content []map[string]any
	}
}

func envelopes(t *testing.T, lines []string) []readEnvelope {
	t.Helper()
	out := make([]readEnvelope, len(lines))
	for i, l := range lines {
		if err := json.Unmarshal([]byte(l), &out[i]); err != nil {
			t.Fatalf("%s: %v", l, err)
		}
	}
	return out
}

func TestAnAntigravityTranscriptIsServedAsClaudeEnvelopes(t *testing.T) {
	_, dir := archiveDir(t)
	writeSession(t, dir, agySession, agyTranscript...)
	lines, err := transcriptOf(ArchiveOf(dir), agySession)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range envelopes(t, lines) {
		if e.Type != e.Message.Role || e.UUID == "" || e.SessionID != agySession || e.Timestamp == "" || e.IsSidechain || len(e.Message.Content) != 1 {
			t.Errorf("%+v", e)
		}
		block, _ := json.Marshal(e.Message.Content[0])
		got = append(got, e.Type+" "+string(block))
	}
	want := []string{
		`user {"text":"fix it\n\nand test it","type":"text"}`,
		`assistant {"thinking":"Two calls.","type":"thinking"}`,
		`assistant {"id":"agy-step-1-0","input":{"CommandLine":"go test ./...","WaitMsBeforeAsync":"5000"},"name":"run_command","type":"tool_use"}`,
		`assistant {"id":"agy-step-1-1","input":{"Path":"/a"},"name":"read_file","type":"tool_use"}`,
		`user {"content":"FAIL","is_error":true,"tool_use_id":"agy-step-1-0","type":"tool_result"}`,
		`user {"content":"file does not exist","is_error":true,"tool_use_id":"agy-step-1-1","type":"tool_result"}`,
		`assistant {"text":"Done.","type":"text"}`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The uuid is the one the daemon's normalizer gives the same step.
func TestAnAntigravityEnvelopeHasTheDaemonsUUID(t *testing.T) {
	r := agyReader{id: "s"}
	e := envelopes(t, r.lines(`{"step_index":0,"type":"USER_INPUT","content":"hi"}`))
	if e[0].UUID != "ab87d9da-62eb-369f-ab79-0321586f5ad6" {
		t.Fatal(e[0].UUID)
	}
}

func TestAnAntigravitySidechainIsMarkedAndNoPartOfTheAnswer(t *testing.T) {
	_, dir := archiveDir(t)
	writeSession(t, dir, agySession, agyTranscript...)
	writeSidechain(t, dir, agySession, "c1", "", agyTranscript[6])
	lines, err := transcriptOf(ArchiveOf(dir), agySession)
	if err != nil {
		t.Fatal(err)
	}
	side := envelopes(t, lines)[len(lines)-1]
	if !side.IsSidechain || side.SessionID != "c1" {
		t.Fatalf("%+v", side)
	}
	answer, err := ArchiveOf(dir).LastAnswer(t.Context(), agySession)
	if err != nil || answer.Text == nil || *answer.Text != "Done." || *answer.At != "2026-12-25T02:00:45Z" {
		t.Fatalf("%+v %v", answer, err)
	}
}

func TestAPlannerErrorIsAnErrorResult(t *testing.T) {
	r := agyReader{id: "s"}
	got := r.lines(`{"step_index":1,"type":"PLANNER_RESPONSE","error":"quota"}`)
	if !slices.Equal(got, []string{`{"type":"result","subtype":"error","is_error":true,"result":"quota","session_id":"s"}`}) {
		t.Fatal(got)
	}
}

// What the other harnesses write stays verbatim, also a line that mentions a step_index.
func TestALineThatIsNoAntigravityStepIsVerbatim(t *testing.T) {
	for _, line := range []string{
		`{"type":"user","message":{"content":"what is \"step_index\"?"}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","input":{"step_index":1}}]}}`,
		`{"role":"user","content":"kimi"}`,
		`not json "step_index"`,
	} {
		if got := (&agyReader{id: "s"}).lines(line); !slices.Equal(got, []string{line}) {
			t.Errorf("%s: %q", line, got)
		}
	}
}
