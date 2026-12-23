package transcripthost

import (
	"encoding/json"
	"errors"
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

// LastAnswer reads the session's last answer as the desk's daemon does (AnswerOf in
// qits-workspace-godaemon): a prompt starts a new one, a tool's result does not, and what a
// subagent said is no part of it. A session that is not in the archive has none.
func (a Archive) LastAnswer(sessionID string) (Answer, error) {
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
