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
// (qits-4935). Where a UUID is all that is known of an agent's project, it is said and the slug left out.
func TestTheWaitEventsNameTheirProjectsSlug(t *testing.T) {
	e := newEnv(t)
	project, away := uuid.New(), uuid.New()
	e.s.Twins = slugOf{project.String(): "qits"}
	for of, want := range map[uuid.UUID]string{project: `"projectId":"qits","projectSlug":"qits"`, away: `"projectId":"` + away.String() + `"`} {
		p, closed := of.String(), store.AgentWait{ID: uuid.New(), ProjectSlug: ptr("qits"), WorkID: ptr(uuid.New()), ClosedEventID: ptr(uuid.New())}
		events := []eventstream.Event{{Payload: agentWaitOpened{ProjectID: p}}, {Payload: agentWaitChanged{ProjectID: p}}, {Payload: agentWaitClosed{ProjectID: p}}}
		if of == project {
			events = append(events, deskClosedEvent(closed), projectAgentClosedEvent(closed), projectAgentNoticeEvent(closed, uuid.New(), time.Now(), joined{}))
		}
		for _, event := range events {
			raw, err := json.Marshal(e.s.withTwins(e.ctx(), event).Payload)
			if err != nil || !strings.Contains(string(raw), want) || of == away && strings.Contains(string(raw), "projectSlug") {
				t.Errorf("%T: %s, want %s", event.Payload, raw, want)
			}
		}
	}
}

// The project of an agent's repository is its slug, which the git host alone tells; one that could not be
// read is asked for again (qits-4950).
func TestAnUnreadProjectIsNotRemembered(t *testing.T) {
	e := newEnv(t)
	repo := e.repos.byID[testRepo]
	delete(e.repos.byID, testRepo)
	eq(t, e.s.projectOf(e.ctx(), testRepo), "")
	repo.ProjectSlug = "qits"
	e.repos.byID[testRepo] = repo
	eq(t, e.s.projectOf(e.ctx(), testRepo), "qits")
}
