package transcripthost

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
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

// Sessions are every session in the directory, oldest first (by start, a session with no
// timestamp last, then by id).
func (a Archive) Sessions() []Session {
	entries, err := os.ReadDir(a.dir)
	if err != nil {
		return []Session{}
	}
	sessions := []Session{}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), jsonl)
		if !ok || !e.Type().IsRegular() || !daemonproto.ValidSessionID(id) {
			continue
		}
		sc, ok := scanFile(filepath.Join(a.dir, e.Name()))
		if !ok {
			continue
		}
		sessions = append(sessions, Session{SessionID: id, StartedAt: sc.first, EndedAt: sc.last,
			MessageCount: int32(sc.turns), Subagents: listed(a.sidechains(id, true))})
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
	return sessions
}

// Holds tells whether sessionID is one of the directory's sessions. The id is matched against
// the grammar and the directory, never joined onto a path unchecked.
func (a Archive) Holds(sessionID string) bool {
	return daemonproto.ValidSessionID(sessionID) && regular(filepath.Join(a.dir, sessionID+jsonl))
}

// Lines calls emit with the session's JSONL: the main file's non-blank lines, then each sidechain
// introduced by its AgentMetaType marker line. A line is served verbatim, but for an Antigravity
// step, which reads as the envelopes agyReader makes of it. ErrNoSession when the directory
// does not hold the session. emit's error stops the read and is returned.
func (a Archive) Lines(sessionID string, emit func(line string) error) error {
	if !a.Holds(sessionID) {
		return ErrNoSession
	}
	if err := readLines(filepath.Join(a.dir, sessionID+jsonl), readable(&agyReader{id: sessionID}, emit)); err != nil {
		return err
	}
	sub := filepath.Join(a.dir, sessionID, daemonproto.TranscriptSubagents)
	for _, s := range a.sidechains(sessionID, false) {
		if err := emit(metaLine(s)); err != nil {
			return err
		}
		if err := readLines(filepath.Join(sub, "agent-"+s.AgentID+jsonl),
			readable(&agyReader{id: s.AgentID, sidechain: true}, emit)); err != nil {
			return err
		}
	}
	return nil
}

// readable passes each line on to emit as r reads it.
func readable(r *agyReader, emit func(string) error) func(string) error {
	return func(line string) error {
		for _, l := range r.lines(line) {
			if err := emit(l); err != nil {
				return err
			}
		}
		return nil
	}
}

// ErrNoSession is a session the archive does not hold.
var ErrNoSession = errors.New("transcripthost: no such session")

// sidechain is a subagent as it is listed, and the tool_use block that spawned it when the session
// tells it (Antigravity).
type sidechain struct {
	Subagent
	toolUseID *string
}

func listed(chains []sidechain) []Subagent {
	out := make([]Subagent, len(chains))
	for i, c := range chains {
		out[i] = c.Subagent
	}
	return out
}

// sidechains are the session's sidechains by name, the order the library imports them in. count
// scans each for its turns; the transcript needs only the names.
func (a Archive) sidechains(sessionID string, count bool) []sidechain {
	dir := filepath.Join(a.dir, sessionID, daemonproto.TranscriptSubagents)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var chains []sidechain
	var ids []string
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() || !daemonproto.ValidTranscriptFile(daemonproto.TranscriptSubagents+"/"+name) {
			continue
		}
		id := strings.TrimSuffix(strings.TrimPrefix(name, "agent-"), jsonl)
		turns := 0
		if count {
			if sc, ok := scanFile(filepath.Join(dir, name)); ok {
				turns = sc.turns
			}
		}
		m := readMeta(dir, id)
		ids = append(ids, id)
		chains = append(chains, sidechain{Subagent: Subagent{AgentID: id, AgentType: clamp(m.text("agentType"), agentTypeMax),
			Description: clamp(m.text("description"), descriptionMax), MessageCount: int32(turns)}, toolUseID: m.text("toolUseId")})
	}
	spawned := a.agySpawned(sessionID, dir, ids)
	for i := range chains {
		if s, ok := spawned[chains[i].AgentID]; ok {
			chains[i].AgentType, chains[i].Description, chains[i].toolUseID = s.AgentType, s.Description, s.ToolUseID
		}
	}
	return chains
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
func metaLine(s sidechain) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(marker{Type: AgentMetaType, AgentID: s.AgentID, AgentType: s.AgentType,
		Description: s.Description, ToolUseID: s.toolUseID})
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

// scan is one pass over a transcript file: its span and its conversation turns.
type scan struct {
	first, last *time.Time
	turns       int
}

func scanFile(path string) (scan, bool) {
	f, err := openRead(path)
	if err != nil {
		return scan{}, false
	}
	defer f.Close()
	var sc scan
	err = eachLine(f, func(line string) bool {
		var env envelope
		if json.Unmarshal([]byte(line), &env) != nil {
			return true
		}
		stamp, turn := env.Timestamp, env.turn()
		if step, ok := agyStepOf(line); ok {
			stamp, turn = env.CreatedAt, step.turn()
		}
		if ts := timestampOf(stamp); ts != nil {
			if sc.first == nil || ts.Before(*sc.first) {
				sc.first = ts
			}
			if sc.last == nil || ts.After(*sc.last) {
				sc.last = ts
			}
		}
		if turn {
			sc.turns++
		}
		return true
	})
	return sc, err == nil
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

// readLines calls emit with every non-blank line of path. A file that cannot be opened has none.
func readLines(path string, emit func(string) error) error {
	f, err := openRead(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var stop error
	err = eachLine(f, func(line string) bool {
		if strings.TrimSpace(line) != "" {
			stop = emit(line)
		}
		return stop == nil
	})
	if stop != nil {
		return stop
	}
	return err
}
