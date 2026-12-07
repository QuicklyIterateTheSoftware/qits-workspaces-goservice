package agents

import (
	"encoding/json"
	"strings"
	"testing"
)

// The start sends the item's facts only when any is known, as Java's startBody does.
func TestTheStartSendsFactsOnlyWhenKnown(t *testing.T) {
	title := "Fix the login"
	for _, c := range []struct {
		name  string
		facts *EntityFacts
		want  []string
		not   []string
	}{
		{"none known", FactsOf(nil, nil, nil), nil, []string{"entityTitle", "entityStatus", "entityBlocked"}},
		{"a title", FactsOf(&title, nil, nil), []string{`"entityTitle":"Fix the login"`, `"entityStatus":null`, `"entityBlocked":false`}, nil},
	} {
		raw, err := json.Marshal(StartRequest{AgentID: "a", Env: map[string]string{}, EntityFacts: c.facts})
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range c.want {
			if !strings.Contains(string(raw), w) {
				t.Errorf("%s: %s lacks %s", c.name, raw, w)
			}
		}
		for _, n := range c.not {
			if strings.Contains(string(raw), n) {
				t.Errorf("%s: %s names %s", c.name, raw, n)
			}
		}
	}
}
