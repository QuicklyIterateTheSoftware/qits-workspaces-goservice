package agents_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const (
	eventItem = "01a250f3-0000-7000-8000-0000000f0001" // qits-100
	eventNeed = "01a250f3-0000-7000-8000-0000000f0002" // qits-50, which qits-100 needs
)

// itemForms are the ways an event names qits-100, its project and what needs it: the ids beside the
// readable ones, the readable ones in the ids' fields, and the readable ones alone (qits-4935).
var itemForms = map[string]func(item, qualified string, neededBy bool) map[string]any{
	"by its id": func(item, qualified string, needed bool) map[string]any {
		return with(needed, map[string]any{"entityId": item, "projectId": projectID, "qualifiedId": qualified}, "neededBy", eventItem)
	},
	"by its qualified id as the id": func(_, qualified string, needed bool) map[string]any {
		return with(needed, map[string]any{"entityId": qualified, "projectId": "qits", "qualifiedId": qualified}, "neededBy", "qits-100")
	},
	"by its qualified id alone": func(_, qualified string, needed bool) map[string]any {
		return with(needed, map[string]any{"projectSlug": "qits", "qualifiedId": qualified}, "neededByQualifiedIds", "qits-100")
	},
}

func with(needed bool, m map[string]any, field, root string) map[string]any {
	if needed {
		m[field] = []string{root}
	}
	return m
}

func (e *env) hear(consumer, name, event string, bodies ...map[string]any) error {
	e.t.Helper()
	body := map[string]any{}
	for _, b := range bodies {
		for k, v := range b {
			body[k] = v
		}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, l := range e.svc.Listeners() {
		if l.ConsumerID == consumer {
			defer e.idle()
			return l.Handle(context.Background(), nil, eventstream.Frame{ID: event, Name: name, OccurredAt: time.Now(), Payload: string(raw)})
		}
	}
	e.t.Fatal("no listener")
	return nil
}

func (e *env) knowsEventItems() {
	e.projects.mu.Lock()
	defer e.projects.mu.Unlock()
	e.projects.items["qits-100"] = agents.WorkItem{ID: eventItem, QualifiedID: "qits-100", ProjectID: projectID, Status: "IMPLEMENTING"}
	e.projects.items["qits-50"] = agents.WorkItem{ID: eventNeed, QualifiedID: "qits-50", ProjectID: projectID, Status: "IMPLEMENTING"}
	e.projects.items["other-100"] = agents.WorkItem{ID: uuid.NewString(), QualifiedID: "other-100", ProjectID: "another", Status: "IMPLEMENTING"}
}

// Every event of an item reaches the agent that holds it, whichever id the event names it by, and
// whichever its claim was made by.
func TestTheEventsOfAnItemAreHeardByEitherID(t *testing.T) {
	for claimed, claim := range itemForms {
		for told, say := range itemForms {
			t.Run("claimed "+claimed+", told "+told, func(t *testing.T) {
				e, id, dev := holding(t)
				e.knowsEventItems()
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				heard := func(want string) {
					t.Helper()
					if got := deref(e.row(id).PendingText); !strings.Contains(got, want) {
						t.Errorf("the agent was told %q, want %q", got, want)
					}
				}
				claims := func(want int) {
					t.Helper()
					got, err := e.q.ListOpenStandingClaimsByEntity(t.Context(), store.ListOpenStandingClaimsByEntityParams{EntityID: eventItem})
					if err != nil || len(got) != want || want == 1 && got[0].QualifiedID != "qits-100" {
						t.Fatalf("the claims are %+v, %v", got, err)
					}
				}
				standing := func(name, event string, bodies ...map[string]any) {
					t.Helper()
					must(e.hear(agents.StandingAgentsID, name, event, append([]map[string]any{byAlice}, bodies...)...))
				}
				standing(agents.NameEntityAssigned, "ev-1", claim(eventItem, "qits-100", false), map[string]any{"archetype": "TICKET", "title": "x"},
					nobody.fields("previousAssignee", "previousAssigneeType", "previousAssigneeId"), dev.fields("assignee", "assigneeType", "assigneeId"))
				claims(1)
				heard("has assigned qits-100 to you")
				standing(agents.NameEntityCommented, "ev-2", say(eventItem, "qits-100", false), map[string]any{"author": "alice"})
				heard("just commented on qits-100")
				standing(agents.NameEntityCommented, "ev-3", say(eventNeed, "qits-50", true), map[string]any{"author": "alice"})
				heard("just commented on qits-50, which qits-100 needs")
				standing(agents.NameEntityBlockChanged, "ev-4", say(eventNeed, "qits-50", true), map[string]any{"blocked": true})
				heard("(qits-50, which qits-100 needs, was blocked")
				moved := func(status, before string, of map[string]any) map[string]any {
					of["status"], of["statusBefore"] = status, before
					return map[string]any{"entities": []any{of}}
				}
				standing(agents.NameEntityTransitioned, "ev-5", moved("VERIFIED", "IMPLEMENTED", say(eventNeed, "qits-50", true)))
				heard("(qits-50, which qits-100 needs, moved to VERIFIED")
				// Another project's item with the same number is another item.
				standing(agents.NameEntityTransitioned, "ev-6", moved("DONE", "VERIFIED", say(uuid.NewString(), "other-100", false)))
				claims(1)
				standing(agents.NameEntityTransitioned, "ev-7", moved("DONE", "VERIFIED", say(eventItem, "qits-100", false)))
				claims(0)
				standing(agents.NameEntityTransitioned, "ev-8", moved("VERIFIED", "DONE", say(eventItem, "qits-100", false)))
				claims(1)
				standing(agents.NameEntityAssigned, "ev-9", say(eventItem, "qits-100", false), map[string]any{"status": "IMPLEMENTING"},
					dev.fields("previousAssignee", "previousAssigneeType", "previousAssigneeId"), toBob.fields("assignee", "assigneeType", "assigneeId"))
				claims(0)
				heard(aliceTo)
			})
		}
	}
}

// An event whose item has to be looked up and cannot be is owed, and does nothing until it can be: a
// claim is stored with the item's UUID, and an agent whose row lacks the qualified id is found by it. One
// of an item that is not there is settled, and so is one no row can be of.
func TestAnEventOfAnItemThatCannotBeToldIsOwed(t *testing.T) {
	e, id, dev := holding(t)
	e.knowsEventItems()
	assigned := func(event, item string) error {
		return e.hear(agents.StandingAgentsID, agents.NameEntityAssigned, event, map[string]any{"entityId": item, "qualifiedId": item, "projectId": "qits"},
			dev.fields("assignee", "assigneeType", "assigneeId"))
	}
	mentioned := func() error {
		return e.hear(agents.DeskMentionsID, agents.NameEntityCommented, "ev-2", map[string]any{"qualifiedId": "qits-100", "mentions": []string{"desk"}})
	}
	e.projects.down = true
	if err := assigned("ev-1", "qits-100"); err == nil {
		t.Error("the event is settled, although its item is not known")
	}
	if err := mentioned(); err != nil {
		t.Errorf("no agent lacks its qualified id, so the item's UUID is not needed: %v", err)
	}
	e.projects.down = false
	e.stoppedAgent(uuid.NewString()) // of an item qits-projects gives no qualified id, not yet looked at
	e.projects.down = true
	if err := mentioned(); err == nil {
		t.Error("the comment is settled, although its item is not known")
	}
	e.wantPending(id, "")
	e.projects.down = false
	if err := assigned("ev-3", "qits-99"); err != nil {
		t.Error(err)
	}
	e.wantPending(id, "")
	if err := assigned("ev-1", "qits-100"); err != nil {
		t.Error(err)
	}
	if got := deref(e.row(id).PendingText); !strings.Contains(got, "assigned qits-100 to you") {
		t.Errorf("told %q", got)
	}
}

func TestADeskMentionIsStampedByEitherID(t *testing.T) {
	for name, say := range itemForms {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.knowsEventItems()
			id, _ := e.stoppedAgent(eventItem)
			mention := func(event, item, qualified string) {
				if err := e.hear(agents.DeskMentionsID, agents.NameEntityCommented, event, say(item, qualified, false), map[string]any{"mentions": []string{"desk"}}); err != nil {
					t.Fatal(err)
				}
			}
			mention("ev-1", uuid.NewString(), "other-100")
			if e.row(id).DeskAskedAt != nil {
				t.Fatal("another item's comment stamped the agent")
			}
			mention("ev-2", eventItem, "qits-100")
			if e.row(id).DeskAskedAt == nil {
				t.Fatal("the agent is not stamped")
			}
		})
	}
}

// A branch's step is told within the event's project, by either of the project's ids.
func TestABranchsStepIsToldByEitherIDOfItsProject(t *testing.T) {
	for name, c := range map[string]struct {
		project map[string]any
		told    int
	}{
		"both ids":              {map[string]any{"projectId": projectID}, 1},
		"the slug alone":        {map[string]any{}, 1},
		"the slug as the id":    {map[string]any{"projectSlug": nil, "projectId": "qits"}, 1},
		"the id alone":          {map[string]any{"projectSlug": nil, "projectId": projectID}, 1},
		"another project's id":  {map[string]any{"projectSlug": nil, "projectId": uuid.NewString()}, 0},
		"another project's":     {map[string]any{"projectSlug": "other"}, 0},
		"a project of nobody's": {map[string]any{"projectSlug": nil, "projectId": "nowhere"}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			id, _ := e.stoppedAgent("w-own")
			c.project["branch"], c.project["step"], c.project["failure"], c.project["foldSha"] = "ticket/w-own", "FAILED", "CI", "f1"
			e.delivered(c.project)
			if got := e.heard(id, "fyi: your ticket/w-own failed its build in invoices-service-rr-7"); got != c.told {
				t.Fatalf("told %d times, want %d", got, c.told)
			}
		})
	}
}

// The holder of an epic is told which of its items was commented on, whichever ids the event has (qits-5111).
func TestACommentIsNamedByItsOwnItem(t *testing.T) {
	const child = "01a250f3-0000-7000-8000-0000000f0003" // qits-101, of qits-100
	roots := map[string]map[string]any{
		"by its id":                     {"rootEntityId": eventItem, "rootQualifiedId": "qits-100"},
		"by its qualified id as the id": {"rootEntityId": "qits-100"},
		"by its qualified id alone":     {"rootQualifiedId": "qits-100"},
	}
	for form, say := range itemForms {
		t.Run(form, func(t *testing.T) {
			e, id, dev := holding(t)
			e.knowsEventItems()
			e.projects.mu.Lock()
			e.projects.items["qits-101"] = agents.WorkItem{ID: child, QualifiedID: "qits-101", ProjectID: projectID, Status: "IMPLEMENTING"}
			e.projects.mu.Unlock()
			told := func(name, event string, bodies ...map[string]any) string {
				t.Helper()
				if err := e.hear(agents.StandingAgentsID, name, event, append([]map[string]any{byAlice, {"author": "alice"}}, bodies...)...); err != nil {
					t.Fatal(err)
				}
				got := deref(e.row(id).PendingText)
				e.exec("update agent_worktree set pending_text = null where id = $1", uuid.MustParse(id))
				return got
			}
			mention := map[string]any{"mentions": []string{"developer"}}
			if got := told(agents.NameEntityCommented, "ev-1", say(child, "qits-101", false), roots[form], mention); got != "<q.n>(alice just commented on qits-101)</q.n>" {
				t.Errorf("mentioned, it was told %q", got)
			}
			told(agents.NameEntityAssigned, "ev-2", say(eventItem, "qits-100", false), map[string]any{"archetype": "EPIC", "title": "x"},
				dev.fields("assignee", "assigneeType", "assigneeId"))
			if got := told(agents.NameEntityCommented, "ev-3", say(child, "qits-101", false), roots[form], mention); got != "<q.n>(alice just commented on qits-101, of qits-100)</q.n>" {
				t.Errorf("of a task it was told %q", got)
			}
			if got := told(agents.NameEntityCommented, "ev-4", say(eventItem, "qits-100", false), roots[form]); got != "<q.n>(alice just commented on qits-100)</q.n>" {
				t.Errorf("of the held item it was told %q", got)
			}
			if got := told(agents.NameEntityCommented, "ev-5", say(eventNeed, "qits-50", true)); got != "<q.n>(alice just commented on qits-50, which qits-100 needs)</q.n>" {
				t.Errorf("of a needed item it was told %q", got)
			}
		})
	}
}
