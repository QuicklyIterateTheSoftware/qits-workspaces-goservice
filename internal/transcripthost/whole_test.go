package transcripthost

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
)

// The readers of whole transcripts, as they were until qits-5544. The numbers, the last answer and
// the parts are held against them.

// wholeSessions are every session in the directory, oldest first (by start, a session with no
// timestamp last, then by id).
func (a Archive) wholeSessions() []Session {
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
		if err := emit(metaLine(marker{Type: AgentMetaType, AgentID: s.AgentID, AgentType: s.AgentType, Description: s.Description, ToolUseID: s.toolUseID})); err != nil {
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
		maps.Copy(spawned, r.Spawned)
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

// wholeAnswer reads the session's last answer as the desk's daemon does (AnswerOf in
// qits-workspace-godaemon): a prompt starts a new one, a tool's result does not, and what a
// subagent said is no part of it. A session that is not in the archive has none.
func (a Archive) wholeAnswer(sessionID string) (Answer, error) {
	var texts []string
	var at *string
	err := a.Lines(sessionID, func(raw string) error {
		var l answerLine
		if json.Unmarshal([]byte(raw), &l) != nil || l.IsSidechain {
			return nil
		}
		blocks := l.blocks()
		switch l.Type {
		case "user":
			prompt := slices.ContainsFunc(blocks, func(b contentBlock) bool {
				return b.Type != "tool_result" && (b.Type != "text" || strings.TrimSpace(b.Text) != "")
			})
			if prompt && !l.IsMeta {
				texts, at = nil, nil
			}
		case "assistant":
			for _, b := range blocks {
				if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
					texts = append(texts, b.Text)
					if l.Timestamp != "" {
						at = &l.Timestamp
					}
				}
			}
		}
		return nil
	})
	if errors.Is(err, ErrNoSession) {
		return Answer{}, nil
	}
	if err != nil || len(texts) == 0 {
		return Answer{}, err
	}
	text := strings.Join(texts, "\n\n")
	return Answer{Text: &text, At: at}, nil
}

func sessionsOf(a Archive) []Session {
	s, err := a.Sessions(context.Background())
	if err != nil {
		panic(err)
	}
	return s
}
