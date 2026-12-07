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
