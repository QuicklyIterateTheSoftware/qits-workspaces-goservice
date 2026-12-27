package transcripthost

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestTheLastAnswerIsWhatWasSaidSinceTheLastPrompt(t *testing.T) {
	s := `{"type":"assistant","timestamp":"T0","message":{"content":[{"type":"text","text":"before"}]}}`
	prompt := `{"type":"user","message":{"content":"what now?"}}`
	one := `{"type":"assistant","timestamp":"T1","message":{"content":[{"type":"tool_use","name":"x"},{"type":"text","text":"one"}]}}`
	tool := `{"type":"user","message":{"content":[{"type":"tool_result","content":"42"}]}}`
	meta := `{"type":"user","isMeta":true,"message":{"content":"a reminder"}}`
	side := `{"type":"assistant","isSidechain":true,"timestamp":"T9","message":{"content":"a subagent"}}`
	two := `{"type":"assistant","timestamp":"T2","message":{"content":"two"}}`
	for name, c := range map[string]struct {
		lines    []string
		text, at string
	}{
		"texts around a tool, a reminder and a subagent": {[]string{s, prompt, one, tool, meta, side, two}, "one\n\ntwo", "T2"},
		"a prompt nobody answered yet":                   {[]string{s, prompt}, "", ""},
		"a line that is no JSON":                         {[]string{prompt, "{", two}, "two", "T2"},
	} {
		st, _ := newStore(t)
		id := uuid.New()
		if _, err := st.Append(id, "s-1", "main", 0, strings.Join(c.lines, "\n")+"\n"); err != nil {
			t.Fatal(err)
		}
		dir, err := st.AgentDir(id)
		if err != nil {
			t.Fatal(err)
		}
		got, err := ArchiveOf(dir).LastAnswer(t.Context(), "s-1")
		text, at := "", ""
		if got.Text != nil {
			text = *got.Text
		}
		if got.At != nil {
			at = *got.At
		}
		if err != nil || text != c.text || at != c.at {
			t.Errorf("%s: %q at %q (%v), want %q at %q", name, text, at, err, c.text, c.at)
		}
		if none, err := ArchiveOf(dir).LastAnswer(t.Context(), "another"); err != nil || none.Text != nil {
			t.Errorf("%s: an unknown session answers %+v %v", name, none, err)
		}
	}
}
