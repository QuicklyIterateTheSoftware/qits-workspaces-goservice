package transcripthost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
)

// AgentMetaType is the synthetic line type before each sidechain's lines. It is a wire string:
// the frontend's transcript parser splits on it.
const AgentMetaType = "qits_agent_meta"

// The clamps the harness library applies to a sidechain's labels, in UTF-16 units as Java
// counts them.
const (
	agentTypeMax   = 255
	descriptionMax = 1024
	// metaMax bounds a sidechain's meta file read.
	metaMax = 1 << 20
)

// Session is one agent session as the session APIs list it (ArchivedSessionDto). StartedAt and
// EndedAt are the first and last record that carried a timestamp; null when none did.
type Session = apigen.ArchivedSessionDto

// Subagent is a sidechain the session spawned (ArchivedSubagentDto). The labels are agent-written
// text, clamped, and null when the sidechain has no readable meta file.
type Subagent = apigen.ArchivedSubagentDto

// Archive reads the sessions in one agent's directory of the store (ClaudeTranscriptArchive).
// Every session there is the agent's: its own daemon shipped it. Failure is an empty answer: a
// missing directory, an unreadable file and a line that is not JSON are "nothing here".
type Archive struct{ dir string }

// ArchiveOf is the archive over dir.
func ArchiveOf(dir string) Archive { return Archive{dir: dir} }

const (
	// countMost is how much of transcripts not counted yet one request counts. A transcript is
	// that only until CountHeld got to it: after the release that brought it, and after a version
	// before it has run again. The ingest counts what comes in.
	countMost = 32 << 20
	// peekMost is how much of such a session is read at its start and at its end for its span.
	peekMost = 64 << 10
	// peekLines is how many lines that are at its end at most.
	peekLines = 50
)

// Sessions are every session in the directory, oldest first (by start, a session with no
// timestamp last, then by id). They take no longer for a long session than for a short one. Of a
// session that is not counted yet MessageCount is what was counted so far, and an Antigravity
// subagent can lack its labels; the ids and the span are right. The only error is ctx's.
func (a Archive) Sessions(ctx context.Context) ([]Session, error) {
	left := int64(countMost)
	return a.sessions(ctx, &left)
}

// sessions are Sessions, which count at most left bytes on.
func (a Archive) sessions(ctx context.Context, left *int64) ([]Session, error) {
	entries, err := os.ReadDir(a.dir)
	if err != nil {
		return []Session{}, nil
	}
	sessions := []Session{}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), jsonl)
		if !ok || !e.Type().IsRegular() || !daemonproto.ValidSessionID(id) {
			continue
		}
		t := a.main(id)
		main, ok := numbersOf(ctx, t, peekMost, left)
		if ok && !main.whole {
			peekEnd(ctx, t, &main.numbers)
		}
		subagents := a.subagents(ctx, id, main, left)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		sessions = append(sessions, Session{SessionID: id, StartedAt: main.First, EndedAt: main.Last,
			MessageCount: int32(main.Turns), Subagents: subagents})
	}
	slices.SortStableFunc(sessions, func(x, y Session) int {
		switch {
		case x.StartedAt == nil && y.StartedAt != nil:
			return 1
		case x.StartedAt != nil && y.StartedAt == nil:
			return -1
		case x.StartedAt != nil && !x.StartedAt.Equal(*y.StartedAt):
			return x.StartedAt.Compare(*y.StartedAt)
		}
		return strings.Compare(x.SessionID, y.SessionID)
	})
	return sessions, nil
}

// numbersOf are the numbers of t, counted on by at most left bytes, or least when less is left, and
// by its last line, also while that has no newline yet. False when t cannot be read.
func numbersOf(ctx context.Context, t transcript, least int64, left *int64) (counted, bool) {
	most := max(least, *left)
	c, err := count(ctx, t, most)
	if err != nil && c.Offset == 0 {
		return c, false
	}
	*left -= min(*left, c.read)
	if c.tail != "" {
		_ = eachLine(strings.NewReader(c.tail), func(l string) bool {
			if json.Valid([]byte(l)) { // else the daemon is still sending it
				c.take(l)
			}
			return true
		})
	}
	return c, true
}

// peekEnd widens the span of n to the last lines of t.
func peekEnd(ctx context.Context, t transcript, n *numbers) {
	f, err := openRead(t.path)
	if err != nil {
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return
	}
	last, _, err := readBack(ctx, f, info.Size(), Wanted{Subagent: "", Before: nil, Lines: peekLines, Bytes: peekMost})
	if err != nil {
		return
	}
	var end numbers
	for _, s := range last {
		if !s.cut {
			end.take(s.text)
		}
	}
	n.span(end.First)
	n.span(end.Last)
}

// Holds tells whether sessionID is one of the directory's sessions. The id is matched against
// the grammar and the directory, never joined onto a path unchecked.
func (a Archive) Holds(sessionID string) bool {
	return daemonproto.ValidSessionID(sessionID) && regular(filepath.Join(a.dir, sessionID+jsonl))
}

// ErrNoSession is a session the archive does not hold.
var ErrNoSession = errors.New("transcripthost: no such session")

// subagentIDs are the session's subagents by the name of their files, the order the library imports
// them in.
func (a Archive) subagentIDs(sessionID string) []string {
	entries, err := os.ReadDir(filepath.Join(a.dir, sessionID, daemonproto.TranscriptSubagents))
	if err != nil {
		return nil
	}
	var ids []string
	for _, e := range entries {
		if e.Type().IsRegular() && daemonproto.ValidTranscriptFile(daemonproto.TranscriptSubagents+"/"+e.Name()) {
			ids = append(ids, strings.TrimSuffix(strings.TrimPrefix(e.Name(), "agent-"), jsonl))
		}
	}
	return ids
}

// subagents are the session's subagents, whose own numbers are main.
func (a Archive) subagents(ctx context.Context, sessionID string, main counted, left *int64) []Subagent {
	ids := a.subagentIDs(sessionID)
	turns, spawned := a.countSubagents(ctx, sessionID, ids, main, left)
	out := make([]Subagent, len(ids))
	for i, id := range ids {
		m := a.markerOf(sessionID, id, spawned)
		out[i] = Subagent{AgentID: id, AgentType: m.AgentType, Description: m.Description, MessageCount: int32(turns[i])}
	}
	return out
}

// countSubagents are the turns of the subagents ids, and the markers of those an Antigravity call
// started: no meta file ships with them, but the call is in the transcript of the parent, the
// session or another subagent.
func (a Archive) countSubagents(ctx context.Context, sessionID string, ids []string, main counted, left *int64) ([]int, map[string]marker) {
	turns, spawned := make([]int, len(ids)), map[string]marker{}
	if !main.Other {
		maps.Copy(spawned, main.Agy.Spawned)
	}
	for i, id := range ids {
		if n, ok := numbersOf(ctx, a.subagent(sessionID, id), 0, left); ok {
			turns[i] = n.Turns
			if !main.Other {
				maps.Copy(spawned, n.Agy.Spawned)
			}
		}
	}
	return turns, spawned
}

// markerOf is what a subagent is labelled with and anchored to: by the call that spawned it, else
// by its meta file.
func (a Archive) markerOf(sessionID, id string, spawned map[string]marker) marker {
	m, ok := spawned[id]
	if !ok {
		meta := readMeta(filepath.Join(a.dir, sessionID, daemonproto.TranscriptSubagents), id)
		m = marker{AgentType: clamp(meta.text("agentType"), agentTypeMax),
			Description: clamp(meta.text("description"), descriptionMax), ToolUseID: meta.text("toolUseId")}
	}
	m.Type, m.AgentID = AgentMetaType, id
	return m
}

// marker is the sidechain marker line, in the library's key order. A label or anchor the meta
// file does not carry is left out, never written as null.
type marker struct {
	Type        string  `json:"type"`
	AgentID     string  `json:"agentId"`
	AgentType   *string `json:"agentType,omitempty"`
	Description *string `json:"description,omitempty"`
	ToolUseID   *string `json:"toolUseId,omitempty"`
}

// metaLine is the marker before a sidechain. toolUseId anchors the sidechain to the tool_use
// block that spawned it.
func metaLine(m marker) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(m)
	return strings.TrimSuffix(b.String(), "\n")
}

// meta is a sidechain's agent-<id>.meta.json: nil when absent or not a JSON object.
type meta map[string]json.RawMessage

func readMeta(dir, agentID string) meta {
	f, err := openRead(filepath.Join(dir, "agent-"+agentID+".meta.json"))
	if err != nil {
		return nil
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, metaMax+1))
	if err != nil || len(raw) > metaMax {
		return nil
	}
	var m meta
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

// text is the field as the library's Json.asText(null) reads it: a string as is, a number or a
// boolean as its text, anything else null.
func (m meta) text(field string) *string { return asText(m[field]) }

// asText reads a JSON value as Json.asText(null) does.
func asText(raw json.RawMessage) *string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil
	}
	switch raw[0] {
	case '"':
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return nil
		}
		return &s
	case 't', 'f':
		s := string(raw)
		if s == "true" || s == "false" {
			return &s
		}
	case 'n', '{', '[':
		return nil
	default:
		var n json.Number
		if json.Unmarshal(raw, &n) == nil {
			s := n.String()
			return &s
		}
	}
	return nil
}

// clamp cuts s to n UTF-16 units, as Java's substring does, never splitting a pair.
func clamp(s *string, n int) *string {
	if s == nil {
		return nil
	}
	units := 0
	for i, r := range *s {
		w := 1
		if utf16.IsSurrogate(r) || r > 0xFFFF {
			w = 2
		}
		if units+w > n {
			c := (*s)[:i]
			return &c
		}
		units += w
	}
	return s
}

// envelope is the part of a transcript line the listing reads.
type envelope struct {
	Type      json.RawMessage `json:"type"`
	IsMeta    json.RawMessage `json:"isMeta"`
	Timestamp json.RawMessage `json:"timestamp"`
	Message   json.RawMessage `json:"message"`
	// CreatedAt is the timestamp of an Antigravity step.
	CreatedAt json.RawMessage `json:"created_at"`
}

// turn is a conversation turn by the harness's own rule: a user or assistant envelope, not
// meta, carrying text (a non-blank string content, or a content block of type text).
func (e envelope) turn() bool {
	t := asText(e.Type)
	if t == nil || (*t != "user" && *t != "assistant") {
		return false
	}
	if b := asText(e.IsMeta); b != nil && strings.EqualFold(*b, "true") {
		return false
	}
	var message map[string]json.RawMessage
	if json.Unmarshal(e.Message, &message) != nil {
		return false
	}
	content := bytes.TrimSpace(message["content"])
	if len(content) > 0 && content[0] == '"' {
		var s string
		return json.Unmarshal(content, &s) == nil && strings.TrimSpace(s) != ""
	}
	var blocks []json.RawMessage
	if json.Unmarshal(content, &blocks) != nil {
		return false
	}
	for _, b := range blocks {
		var block map[string]json.RawMessage
		if json.Unmarshal(b, &block) == nil {
			if t := asText(block["type"]); t != nil && *t == "text" {
				return true
			}
		}
	}
	return false
}

// timestampOf reads an ISO-8601 instant; nil when absent or unreadable.
func timestampOf(raw json.RawMessage) *time.Time {
	s := asText(raw)
	if s == nil {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, *s)
	if err != nil {
		return nil
	}
	t = t.UTC()
	return &t
}
