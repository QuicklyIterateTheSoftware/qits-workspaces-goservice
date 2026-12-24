package waits

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

type slugOf map[string]string

func (s slugOf) ProjectSlug(_ context.Context, id string) string {
	if v := s[id]; v != "" {
		return v
	}
	return id
}
func (slugOf) WorkQualifiedID(context.Context, string) string { return "qits-7" }

// Every event of a wait names its project by the slug, in projectId as before and in projectSlug
// (qits-4935); a slug that is not known is left out, and the UUID is said.
func TestTheWaitEventsNameTheirProjectsSlug(t *testing.T) {
	e := newEnv(t)
	project, away := uuid.New(), uuid.New()
	e.s.Twins = slugOf{project.String(): "qits"}
	for of, want := range map[uuid.UUID]string{project: `"projectId":"qits","projectSlug":"qits"`, away: `"projectId":"` + away.String() + `"`} {
		p, closed := of.String(), store.AgentWait{ID: uuid.New(), DeskProjectID: &of, ProjectAgentProjectID: &of, WorkID: ptr(uuid.New()), ClosedEventID: ptr(uuid.New())}
		for _, event := range []eventstream.Event{
			{Payload: agentWaitOpened{ProjectID: p}}, {Payload: agentWaitChanged{ProjectID: p}}, {Payload: agentWaitClosed{ProjectID: p}},
			deskClosedEvent(closed), projectAgentClosedEvent(closed), projectAgentNoticeEvent(closed, uuid.New(), time.Now(), joined{}),
		} {
			raw, err := json.Marshal(e.s.withTwins(e.ctx(), event).Payload)
			if err != nil || !strings.Contains(string(raw), want) || of == away && strings.Contains(string(raw), "projectSlug") {
				t.Errorf("%T: %s, want %s", event.Payload, raw, want)
			}
		}
	}
}
