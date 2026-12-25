package transcripthost

import (
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

// Antigravity (AGY) writes its own transcript lines: one step each, with a step_index, a type in
// capitals and created_at. The store keeps them as shipped; the archive reads them as the Claude
// envelopes its readers know, the ones the daemon renders a live session with (qits-5300,
// AgyTranscriptNormalizer in qits-workspace-godaemon). Change both together.

const (
	agyUserInput = "USER_INPUT"
	agyPlanner   = "PLANNER_RESPONSE"
	agyGeneric   = "GENERIC"
	agySystem    = "SYSTEM_MESSAGE"
	agySpawn     = "invoke_subagent"
)

// agyStep is one line of an Antigravity transcript.
type agyStep struct {
	StepIndex *int   `json:"step_index"`
	Type      string `json:"type"`
	CreatedAt string `json:"created_at"`
	Content   string `json:"content"`
	Thinking  string `json:"thinking"`
	Error     string `json:"error"`
	ExitCode  *int   `json:"exit_code"`
	ToolCalls []struct {
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	} `json:"tool_calls"`
}

// agyStepOf reads line as an Antigravity step. Only a line with a step_index and a type is one:
// no other harness writes a step_index.
func agyStepOf(line string) (agyStep, bool) {
	if !strings.Contains(line, `"step_index"`) {
		return agyStep{}, false
	}
	var s agyStep
	if json.Unmarshal([]byte(line), &s) != nil || s.StepIndex == nil || s.Type == "" {
		return agyStep{}, false
	}
	return s, true
}

// turn is a conversation turn: what a person asked, or a text the model answered.
func (s agyStep) turn() bool {
	switch s.Type {
	case agyUserInput:
		return agyRequests(s.Content) != ""
	case agyPlanner:
		return !blank(s.Content)
	case agySystem:
		return agyTask(s) != ""
	}
	return false
}

// agyTask is what a subagent was started for. Its conversation opens with that, as a message from
// its parent; no conversation of a person opens with a SYSTEM_MESSAGE.
func agyTask(s agyStep) string {
	if *s.StepIndex != 0 || s.Type != agySystem {
		return ""
	}
	_, message, _ := strings.Cut(s.Content, "\n<SYSTEM_MESSAGE>\n[Message] ")
	_, text, _ := strings.Cut(message, " content=")
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), "</SYSTEM_MESSAGE>"))
}

// agyReader turns the lines of one transcript file into envelopes, in order: a result names no
// call, so it answers the oldest call that has none yet.
type agyReader struct {
	// id is the session, or the sidechain in its own file: step indexes start again there.
	id        string
	sidechain bool
	pending   []agyCall
	// spawned are the subagents the calls started, by id, for the marker before their lines.
	spawned map[string]marker
}

// agyCall is a tool call that has no result yet.
type agyCall struct {
	id, name string
	args     map[string]any
}

// agyChildID is where the result of a spawning call names the subagent.
var agyChildID = regexp.MustCompile(`"conversationId":\s*"([A-Za-z0-9_-]+)"`)

// spawn remembers the subagents that result, the answer to call, names.
func (r *agyReader) spawn(call agyCall, result string) {
	if call.name != agySpawn {
		return
	}
	label := func(arg string) *string {
		if s, ok := call.args[arg].(string); ok && !blank(s) {
			return &s
		}
		return nil
	}
	for _, m := range agyChildID.FindAllStringSubmatch(result, -1) {
		if r.spawned == nil {
			r.spawned = map[string]marker{}
		}
		r.spawned[m[1]] = marker{AgentType: clamp(label("TypeName"), agentTypeMax),
			Description: clamp(label("Role"), descriptionMax), ToolUseID: &call.id}
	}
}

// callID names a tool call; index is -1 for a result no call is known for. A sidechain's steps
// count from 0 too, so its calls carry its id.
func (r *agyReader) callID(step, index int) string {
	id := fmt.Sprintf("agy-step-%d", step)
	if r.sidechain {
		id = fmt.Sprintf("agy-%s-step-%d", r.id, step)
	}
	if index >= 0 {
		id += fmt.Sprintf("-%d", index)
	}
	return id
}

// lines are what one stored line reads as: itself when it is no Antigravity step, and none for a
// step that is not part of the conversation (SYSTEM_MESSAGE, CHECKPOINT).
func (r *agyReader) lines(line string) []string {
	s, ok := agyStepOf(line)
	if !ok {
		return []string{line}
	}
	switch s.Type {
	case agyUserInput:
		if text := agyRequests(s.Content); text != "" {
			return []string{r.envelope(s, "user", "user", agyBlock{Type: "text", Text: text})}
		}
	case agySystem:
		if text := agyTask(s); text != "" {
			return []string{r.envelope(s, "user", "user", agyBlock{Type: "text", Text: text})}
		}
	case agyPlanner:
		var out []string
		if !blank(s.Thinking) {
			out = append(out, r.envelope(s, "assistant", "thinking", agyBlock{Type: "thinking", Thinking: s.Thinking}))
		}
		if !blank(s.Content) {
			out = append(out, r.envelope(s, "assistant", "text", agyBlock{Type: "text", Text: s.Content}))
		}
		for i, c := range s.ToolCalls {
			name := strings.TrimSpace(c.Name)
			if name == "" {
				name = "tool"
			}
			id, args := r.callID(*s.StepIndex, i), agyArgs(c.Args)
			r.pending = append(r.pending, agyCall{id: id, name: name, args: args})
			out = append(out, r.envelope(s, "assistant", fmt.Sprintf("tool-%d", i),
				agyBlock{Type: "tool_use", ID: id, Name: name, Input: args}))
		}
		if !blank(s.Error) {
			out = append(out, encodeLine(agyError{Type: "result", Subtype: "error", IsError: true, Result: s.Error, SessionID: r.id}))
		}
		return out
	case agyGeneric:
		// The step is a call's result even when it has nothing to show, so it always takes its call.
		call := agyCall{id: r.callID(*s.StepIndex, -1)}
		if len(r.pending) > 0 {
			call, r.pending = r.pending[0], r.pending[1:]
		}
		r.spawn(call, s.Content)
		failed := !blank(s.Error) || s.ExitCode != nil && *s.ExitCode != 0
		text := s.Content
		if blank(text) {
			text = s.Error
		}
		if !blank(text) || failed {
			return []string{r.envelope(s, "user", "tool_result",
				agyBlock{Type: "tool_result", ToolUseID: call.id, Content: &text, IsError: failed})}
		}
	}
	return nil
}

// agySpawned are the labels and anchors of an Antigravity session's subagents, by id: no meta file
// ships with them, but the call that started each is in the transcript of its parent, the session
// or another subagent. Nil for a session of another harness.
func (a Archive) agySpawned(sessionID, subagents string, ids []string) map[string]marker {
	spawned := map[string]marker{}
	read := func(path string, r *agyReader) bool {
		stop := errors.New("no Antigravity transcript")
		err := readLines(path, func(line string) error {
			if _, ok := agyStepOf(line); !ok {
				return stop
			}
			r.lines(line)
			return nil
		})
		maps.Copy(spawned, r.spawned)
		return err == nil
	}
	if len(ids) == 0 || !read(filepath.Join(a.dir, sessionID+jsonl), &agyReader{id: sessionID}) {
		return nil
	}
	for _, id := range ids {
		read(filepath.Join(subagents, "agent-"+id+jsonl), &agyReader{id: id, sidechain: true})
	}
	return spawned
}

type agyBlock struct {
	Type      string         `json:"type"`
	Text      string         `json:"text,omitempty"`
	Thinking  string         `json:"thinking,omitempty"`
	ID        string         `json:"id,omitempty"`
	Name      string         `json:"name,omitempty"`
	Input     map[string]any `json:"input,omitempty"`
	ToolUseID string         `json:"tool_use_id,omitempty"`
	Content   *string        `json:"content,omitempty"`
	IsError   bool           `json:"is_error,omitempty"`
}

type agyMessage struct {
	Role    string     `json:"role"`
	Content []agyBlock `json:"content"`
}

type agyEnvelope struct {
	Type        string     `json:"type"`
	Message     agyMessage `json:"message"`
	UUID        string     `json:"uuid"`
	SessionID   string     `json:"sessionId,omitempty"`
	Timestamp   string     `json:"timestamp,omitempty"`
	IsSidechain bool       `json:"isSidechain,omitempty"`
	AgentID     string     `json:"agentId,omitempty"`
}

type agyError struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	IsError   bool   `json:"is_error"`
	Result    string `json:"result"`
	SessionID string `json:"session_id,omitempty"`
}

// envelope is one block of a step. Its uuid is the daemon's for the same step and kind, so a
// reader that has the live line does not show the archived one again.
func (r *agyReader) envelope(s agyStep, role, kind string, block agyBlock) string {
	id := md5.Sum(fmt.Appendf(nil, "qits-agy:%s:%d:%s", r.id, *s.StepIndex, kind))
	id[6] = id[6]&0x0f | 0x30
	id[8] = id[8]&0x3f | 0x80
	e := agyEnvelope{Type: role, Message: agyMessage{Role: role, Content: []agyBlock{block}},
		UUID: uuid.UUID(id).String(), SessionID: r.id, Timestamp: s.CreatedAt}
	if r.sidechain {
		e.IsSidechain, e.AgentID = true, r.id
	}
	return encodeLine(e)
}

func encodeLine(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// agyRequests is what the person wrote in a USER_INPUT step: the text of every <USER_REQUEST>
// block, a blank line between them, without the metadata blocks beside them. A content with no
// such block is the request itself.
func agyRequests(content string) string {
	const open, end = "<USER_REQUEST>", "</USER_REQUEST>"
	_, rest, found := strings.Cut(content, open)
	if !found {
		return strings.TrimSpace(content)
	}
	var texts []string
	for found {
		var text string
		text, rest, _ = strings.Cut(rest, end)
		if text = strings.TrimSpace(text); text != "" {
			texts = append(texts, text)
		}
		_, rest, found = strings.Cut(rest, open)
	}
	return strings.Join(texts, "\n\n")
}

// agyArgs are a call's arguments: Antigravity stores a string as JSON text in a string.
func agyArgs(args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	for k, v := range args {
		out[k] = v
		if s, ok := v.(string); ok && len(s) >= 2 && s[0] == '"' {
			var text string
			if json.Unmarshal([]byte(s), &text) == nil {
				out[k] = text
			}
		}
	}
	return out
}

func blank(s string) bool { return strings.TrimSpace(s) == "" }
