package agents

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The issue shows the text of the line as qits-observability makes it: at most 200 characters, without what is in
// quotation marks, and without numbers.
func TestTheAlarmOfTheDeskNamesTheWayBack(t *testing.T) {
	const back = "`qits projects desk harness CLAUDE`, then `qits projects desk conversation new --force`"
	for name, desk := range map[string]bool{"desk": true, "helper": false, "desk-2": false} {
		var out bytes.Buffer
		s := &Service{Log: slog.New(slog.NewJSONHandler(&out, nil)), agyAlarms: map[uuid.UUID]string{}}
		s.agyAlarm(store.AgentWorktree{ID: uuid.New(), AgentName: &name, WorkspaceID: new(int64)}, agyNoTurn)
		var line struct{ Level, Msg, Reason string }
		if err := json.Unmarshal(out.Bytes(), &line); err != nil {
			t.Fatal(err)
		}
		if line.Level != "ERROR" || line.Reason != agyNoTurn || strings.Contains(line.Msg, back) != desk || strings.Contains(line.Msg, "/desk") != desk {
			t.Errorf("%s: %+v", name, line)
		}
		if len(line.Msg) > 200 || strings.ContainsAny(line.Msg, `'"0123456789`) {
			t.Errorf("%s: an issue does not show all of %q (%d characters)", name, line.Msg, len(line.Msg))
		}
	}
}
