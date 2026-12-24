package agents

import (
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The waits in the list of agents name their item as the list of waits does (qits-5106).
func TestAnAgentsWaitShowsItsItem(t *testing.T) {
	w := store.AgentWait{AgentID: ptr(uuid.New())}
	if v := waitView(w); v.Work != "" {
		t.Error(v.Work)
	}
	w.WorkQualifiedID = ptr("qits-7")
	if v := waitView(w); v.Work != "qits-7" {
		t.Error(v.Work)
	}
}
