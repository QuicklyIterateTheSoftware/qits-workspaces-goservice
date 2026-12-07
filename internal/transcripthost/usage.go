package transcripthost

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"time"
)

// Usage is the Claude usage one assistant message records (TranscriptUsage.Usage).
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
// "type":"assistant" whose message has an id and a usage object counts. A missing number is 0.
// Any other line, and one that does not parse, records none.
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
	if t := textual(l.Type); t == nil || *t != "assistant" {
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
