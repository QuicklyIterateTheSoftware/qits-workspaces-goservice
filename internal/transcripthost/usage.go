package transcripthost

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
)

// Usage is the usage one assistant message records (TranscriptUsage.Usage): a Claude message, or a
// step of an Antigravity transcript.
type Usage struct {
	MessageID string
	// Model is nil when the line names none.
	Model                                *string
	InputTokens, OutputTokens            int64
	CacheCreationTokens, CacheReadTokens int64
	// At is the line's timestamp; nil when absent or unreadable.
	At *time.Time
	// Cwd is the line's working directory; nil when absent.
	Cwd *string
}

// UsageOf is the usage a transcript line records (TranscriptUsage.of): only a line of
// "type":"assistant" whose message has an id and a usage object counts, and an Antigravity step
// that carries token counts (agyUsageOf). A missing number is 0. Any other line, and one that does
// not parse, records none.
func UsageOf(line string) (Usage, bool) {
	if strings.TrimSpace(line) == "" {
		return Usage{}, false
	}
	var l struct {
		Type      json.RawMessage `json:"type"`
		Timestamp json.RawMessage `json:"timestamp"`
		Cwd       json.RawMessage `json:"cwd"`
		Message   json.RawMessage `json:"message"`
	}
	if json.Unmarshal([]byte(line), &l) != nil {
		return Usage{}, false
	}
	t := textual(l.Type)
	if t != nil && (*t == "PLANNER_RESPONSE" || *t == "CHECKPOINT") {
		return agyUsageOf(line)
	}
	if t == nil || *t != "assistant" {
		return Usage{}, false
	}
	var m struct {
		ID    json.RawMessage `json:"id"`
		Model json.RawMessage `json:"model"`
		Usage json.RawMessage `json:"usage"`
	}
	if !isObject(l.Message) || json.Unmarshal(l.Message, &m) != nil {
		return Usage{}, false
	}
	id := textual(m.ID)
	if !isObject(m.Usage) || id == nil || strings.TrimSpace(*id) == "" {
		return Usage{}, false
	}
	var u map[string]json.RawMessage
	if json.Unmarshal(m.Usage, &u) != nil {
		return Usage{}, false
	}
	var at *time.Time
	if ts := textual(l.Timestamp); ts != nil {
		if t, err := time.Parse(time.RFC3339Nano, *ts); err == nil {
			t = t.UTC()
			at = &t
		}
	}
	return Usage{
		MessageID: *id, Model: textual(m.Model),
		InputTokens: number(u["input_tokens"]), OutputTokens: number(u["output_tokens"]),
		CacheCreationTokens: number(u["cache_creation_input_tokens"]), CacheReadTokens: number(u["cache_read_input_tokens"]),
		At: at, Cwd: textual(l.Cwd),
	}, true
}

// agyUsageOf is the usage of an Antigravity step (qits-5301): a model response, or the CHECKPOINT
// a compaction writes, which names no model. The counts are beside the step's index, which is its
// identity in the file. input_tokens leaves out the cached ones, as Claude's does.
func agyUsageOf(line string) (Usage, bool) {
	var s struct {
		StepIndex *int64          `json:"step_index"`
		CreatedAt json.RawMessage `json:"created_at"`
		Model     json.RawMessage `json:"model"`
		Input     json.RawMessage `json:"input_tokens"`
		Output    json.RawMessage `json:"output_tokens"`
		CacheRead json.RawMessage `json:"cache_read_tokens"`
	}
	if json.Unmarshal([]byte(line), &s) != nil || s.StepIndex == nil || s.Input == nil && s.Output == nil && s.CacheRead == nil {
		return Usage{}, false
	}
	return Usage{MessageID: agyStepID + strconv.FormatInt(*s.StepIndex, 10), Model: textual(s.Model),
		InputTokens: number(s.Input), OutputTokens: number(s.Output), CacheReadTokens: number(s.CacheRead),
		At: timestampOf(s.CreatedAt)}, true
}

// agyStepID starts the message id of an Antigravity step.
const agyStepID = "agy-step-"

// inFile tells the steps of a sidechain from the main file's: step indexes start again in each
// file, and a message is counted once per session. A Claude message id is unique as it is.
func (u Usage) inFile(file string) Usage {
	if file != daemonproto.TranscriptMain && strings.HasPrefix(u.MessageID, agyStepID) {
		u.MessageID = file + "#" + u.MessageID
	}
	return u
}

// FirstPerMessage are the usages of lines, each message once (its first line wins), in the
// order first seen.
func FirstPerMessage(lines []string) []Usage {
	seen := map[string]bool{}
	var out []Usage
	for _, line := range lines {
		if u, ok := UsageOf(line); ok && !seen[u.MessageID] {
			seen[u.MessageID] = true
			out = append(out, u)
		}
	}
	return out
}

// textual is a JSON string's value; nil for anything else (Jackson's isTextual).
func textual(raw json.RawMessage) *string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return nil
	}
	return &s
}

func isObject(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && raw[0] == '{'
}

// number is a JSON number as Jackson's asLong reads it (a fraction truncated); 0 for anything
// else.
func number(raw json.RawMessage) int64 {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || !(raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9') {
		return 0
	}
	var n json.Number
	if json.Unmarshal(raw, &n) != nil {
		return 0
	}
	if i, err := n.Int64(); err == nil {
		return i
	}
	f, err := n.Float64()
	if err != nil || math.IsNaN(f) || f >= math.MaxInt64 || f <= math.MinInt64 {
		return 0
	}
	return int64(f)
}
