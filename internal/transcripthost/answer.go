package transcripthost

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
)

// Answer is what an agent said since the last prompt it got: its texts in order, a blank line
// between them, and when the last one came. Text is nil while there is none.
type Answer struct {
	Text *string
	At   *string
}

type answerLine struct {
	Type        string `json:"type"`
	IsSidechain bool   `json:"isSidechain"`
	IsMeta      bool   `json:"isMeta"`
	Timestamp   string `json:"timestamp"`
	Message     struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// blocks is a message's content; a plain string is one text.
func (l answerLine) blocks() []contentBlock {
	var text string
	if json.Unmarshal(l.Message.Content, &text) == nil {
		return []contentBlock{{Type: "text", Text: text}}
	}
	var out []contentBlock
	_ = json.Unmarshal(l.Message.Content, &out)
	return out
}

const (
	// answerBack is how far back from the end the texts of an answer are looked for. Only while
	// there is none it goes on: no answer is not "too far back".
	answerBack = 64 << 20
	// answerMost ends an answer at the text that fills it.
	answerMost = 1 << 20
	// answerCut opens an answer whose start was left out for one of the two.
	answerCut = "[Older parts of this answer are left out.]"
)

// LastAnswer reads the session's last answer as the desk's daemon does (AnswerOf in
// qits-workspace-godaemon): a prompt starts a new one, a tool's result does not, and what a
// subagent said is no part of it. A session that is not in the archive has none. It reads
// backwards from the end to that prompt, so what was before it costs nothing.
func (a Archive) LastAnswer(ctx context.Context, sessionID string) (Answer, error) {
	if !a.Holds(sessionID) {
		return Answer{}, nil
	}
	f, err := openRead(a.main(sessionID).path)
	if err != nil {
		return Answer{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Answer{}, err
	}
	size := info.Size()
	var back saidBack
	for w := (Wanted{Subagent: "", Before: nil, Lines: 64, Bytes: maxLine}); size > 0; {
		found, start, err := readBack(ctx, f, size, w)
		if err != nil {
			return Answer{}, err
		}
		for _, s := range slices.Backward(found) {
			// An Antigravity result does not find its call here, and need not.
			for _, line := range slices.Backward((&agyReader{id: sessionID}).lines(s.text)) {
				if back.line(line) {
					return back.answer(), nil
				}
			}
		}
		if start == 0 {
			break
		}
		if len(back.texts) > 0 && (size-start >= answerBack || back.size >= answerMost) {
			back.texts = append(back.texts, answerCut)
			break
		}
		w.Before = &start
	}
	return back.answer(), nil
}

// saidBack collects what was said, newest first.
type saidBack struct {
	texts []string
	size  int
	at    *string
}

// line takes the line before the last one taken; true when it is the prompt.
func (s *saidBack) line(raw string) bool {
	var l answerLine
	if json.Unmarshal([]byte(raw), &l) != nil || l.IsSidechain {
		return false
	}
	switch l.Type {
	case "user":
		return !l.IsMeta && slices.ContainsFunc(l.blocks(), func(b contentBlock) bool {
			return b.Type != "tool_result" && (b.Type != "text" || strings.TrimSpace(b.Text) != "")
		})
	case "assistant":
		for _, b := range slices.Backward(l.blocks()) {
			if b.Type != "text" || strings.TrimSpace(b.Text) == "" {
				continue
			}
			s.texts, s.size = append(s.texts, b.Text), s.size+len(b.Text)
			if s.at == nil && l.Timestamp != "" {
				s.at = &l.Timestamp
			}
		}
	}
	return false
}

func (s *saidBack) answer() Answer {
	if len(s.texts) == 0 {
		return Answer{}
	}
	slices.Reverse(s.texts)
	text := strings.Join(s.texts, "\n\n")
	return Answer{Text: &text, At: s.at}
}
