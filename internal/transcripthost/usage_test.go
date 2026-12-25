package transcripthost

import (
	"slices"
	"strings"
	"testing"
)

// Ported from the Java TranscriptUsageTest.

func assistant(id, model, usage, block string) string {
	return `{"type":"assistant","timestamp":"2026-11-25T10:00:00.123Z","cwd":"/workspace/agents/a/qits-qits","sessionId":"s",` +
		`"message":{"id":"` + id + `","type":"message","role":"assistant","model":"` + model + `","content":[` + block + `],` +
		`"usage":` + usage + `}}`
}

const fullUsage = `{"input_tokens":12,"output_tokens":340,"cache_creation_input_tokens":7,"cache_read_input_tokens":51234,"service_tier":"standard"}`

func TestAnAssistantLineYieldsItsMessagesUsage(t *testing.T) {
	u, ok := UsageOf(assistant("msg_1", "claude-opus-5-5", fullUsage, `{"type":"text"}`))
	if !ok || u.MessageID != "msg_1" || *u.Model != "claude-opus-5-5" || u.InputTokens != 12 || u.OutputTokens != 340 ||
		u.CacheCreationTokens != 7 || u.CacheReadTokens != 51234 || !u.At.Equal(at("2026-11-25T10:00:00.123Z")) ||
		*u.Cwd != "/workspace/agents/a/qits-qits" {
		t.Fatalf("%+v", u)
	}
}

func TestAMissingNumberCountsAsZero(t *testing.T) {
	u, ok := UsageOf(assistant("msg_2", "claude-opus-5-5", `{"output_tokens":5,"input_tokens":"many","cache_read_input_tokens":2.9}`, "{}"))
	if !ok || u.InputTokens != 0 || u.OutputTokens != 5 || u.CacheCreationTokens != 0 || u.CacheReadTokens != 2 {
		t.Fatalf("%+v", u)
	}
}

func TestOnlyAnAssistantLineWithAUsageObjectCounts(t *testing.T) {
	for _, line := range []string{
		`{"type":"user","message":{"id":"msg_3","usage":{}}}`,
		`{"type":"assistant","message":{"id":"msg_4","model":"m"}}`,
		`{"type":"assistant","message":{"usage":{}}}`,
		`{"type":"assistant","message":{"id":"  ","usage":{}}}`,
		`{"type":"assistant","message":{"id":7,"usage":{}}}`,
		`{"type":"summary","summary":"x"}`,
	} {
		if _, ok := UsageOf(line); ok {
			t.Errorf("%s counted", line)
		}
	}
}

func TestAGarbageLineIsSkipped(t *testing.T) {
	for _, line := range []string{`{"type":"assistant","message":{"id":`, "not json at all", "", "[1,2]"} {
		if _, ok := UsageOf(line); ok {
			t.Errorf("%q counted", line)
		}
	}
	got := FirstPerMessage([]string{"garbage{", assistant("msg_5", "claude-opus-5-5", fullUsage, "{}"), "[1,2"})
	if len(got) != 1 || got[0].MessageID != "msg_5" {
		t.Fatalf("%+v", got)
	}
}

// Every content block of one message carries its id and usage: the message counts once.
func TestAMessageCountsOnceByItsIDAndItsFirstLineWins(t *testing.T) {
	text := assistant("msg_6", "claude-opus-5-5", fullUsage, `{"type":"text"}`)
	toolUse := assistant("msg_6", "claude-opus-5-5", strings.Replace(fullUsage, `"output_tokens":340`, `"output_tokens":999`, 1), `{"type":"tool_use"}`)
	other := assistant("msg_7", "claude-sonnet-5", `{"input_tokens":1}`, "{}")
	got := FirstPerMessage([]string{text, toolUse, other, text})
	var ids []string
	for _, u := range got {
		ids = append(ids, u.MessageID)
	}
	if !slices.Equal(ids, []string{"msg_6", "msg_7"}) || got[0].OutputTokens != 340 || *got[1].Model != "claude-sonnet-5" {
		t.Fatalf("%+v", got)
	}
}

func TestASidechainLineReadsTheSameWay(t *testing.T) {
	u, ok := UsageOf(`{"parentUuid":"p","isSidechain":true,"agentId":"a1b2c3","type":"assistant",` +
		`"timestamp":"2026-11-25T11:00:00Z","message":{"id":"msg_8","model":"claude-haiku-5","usage":{"input_tokens":3,"output_tokens":4}}}`)
	if !ok || u.MessageID != "msg_8" || *u.Model != "claude-haiku-5" || u.InputTokens != 3 || u.OutputTokens != 4 || u.Cwd != nil {
		t.Fatalf("%+v", u)
	}
}

const agyResponse = `{"step_index":12,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T02:02:41Z","model":"gemini-4-neon-high","input_tokens":3024,"cache_read_tokens":33415,"output_tokens":1016,"content":"x"}`

func TestAnAntigravityResponseYieldsItsUsage(t *testing.T) {
	u, ok := UsageOf(agyResponse)
	if !ok || u.MessageID != "agy-step-12" || u.Model == nil || *u.Model != "gemini-4-neon-high" || u.InputTokens != 3024 ||
		u.OutputTokens != 1016 || u.CacheReadTokens != 33415 || u.CacheCreationTokens != 0 || u.At == nil ||
		!u.At.Equal(at("2026-12-25T02:02:41Z")) {
		t.Fatalf("%+v", u)
	}
	u, ok = UsageOf(`{"step_index":353,"type":"CHECKPOINT","created_at":"2026-12-25T12:04:54Z","input_tokens":495014,"cache_read_tokens":20074,"output_tokens":6052}`)
	if !ok || u.MessageID != "agy-step-353" || u.Model != nil || u.InputTokens != 495014 || u.OutputTokens != 6052 {
		t.Fatalf("%+v", u)
	}
}

func TestAnAntigravityStepWithoutCountsRecordsNone(t *testing.T) {
	for _, line := range []string{
		`{"step_index":1,"type":"PLANNER_RESPONSE","content":"x"}`,
		`{"type":"PLANNER_RESPONSE","input_tokens":1}`,
		`{"step_index":2,"type":"GENERIC","input_tokens":1}`,
		`{"step_index":0,"type":"USER_INPUT","content":"x"}`,
	} {
		if _, ok := UsageOf(line); ok {
			t.Errorf("%s counted", line)
		}
	}
}

// Step indexes start again in a sidechain's file, and the session's messages count once.
func TestAnAntigravitySidechainsStepIsNotTheMainFiles(t *testing.T) {
	u, _ := UsageOf(agyResponse)
	if m, s := u.inFile("main"), u.inFile("subagents/agent-c1.jsonl"); m.MessageID != "agy-step-12" || s.MessageID != "subagents/agent-c1.jsonl#agy-step-12" {
		t.Fatalf("%q %q", m.MessageID, s.MessageID)
	}
	c, _ := UsageOf(assistant("msg_1", "claude-opus-5-5", fullUsage, "{}"))
	if s := c.inFile("subagents/agent-c1.jsonl"); s.MessageID != "msg_1" {
		t.Fatal(s.MessageID)
	}
}
