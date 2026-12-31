package contracts_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	projectsgoldenmasters "qits.wohlben.eu/qits-projects-goservice-golden-masters"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/capture"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// The client sites of the calls to qits-projects, as the call guard names them.
const (
	agentsProjects = "internal/agents.ProjectsClient.do"
	captureFiler   = "internal/capture.WorkFiler.File"
	captureAttach  = "internal/capture.WorkFiler.Attach"
	waitsProjects  = "internal/waits.doJSON"
)

// blockReason is the reason the agent reconcile blocks a ticket with (Java's pact row).
const blockReason = "Its workspace did not come up 3 times in a row with the same cause"

// projectsPact is this service's calls to qits-projects, built from qits-projects-goservice's
// golden masters (qits.<domain>/qits-projects-goservice-golden-masters, qits-3398), the rows of
// the Java service's pact (pacts/qits-workspaces-service_qits-projects-service.json). A request
// body is the one this service sends. A wait's release-request and branch reads go to
// qits-release (releasePact).
func projectsPact(t *testing.T) contracts.ConsumerPact {
	projects := contracts.MustReadGoldenMasters(t, projectsgoldenmasters.FS, "qits-projects-goservice")
	// id and projectId are not read when they are not there: the item is known by its qualified id and the
	// project by its slug (qits-4935).
	work := []string{"qualifiedId", "status", "archetype", "projectSlug"}
	reported := func(trigger contracts.Trigger, client string, w waitingBody, call func(ctx context.Context, base, workID string) error) contracts.GoldenRow {
		body, err := json.Marshal(w)
		if err != nil {
			t.Fatal(err)
		}
		variant := "(agents)"
		if client == waitsProjects {
			variant = "(waits)"
		}
		return contracts.GoldenRow{Trigger: trigger, State: "a ticket with a dispatched agent", OperationID: "reportWorkAgentWaiting",
			Variant: variant, Client: client, Body: body, BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				return call(ctx, base, op.Params["ticketId"])
			}}
	}
	deskTitle, deskText := longestDeskIssue()
	reconcile := contracts.OnSchedule("AgentService.reconcile")
	// known is the project's UUID by its slug, which has its own row below.
	known := func(context.Context, string) (string, bool, error) { return projectID, true, nil }
	waitCreated := contracts.OnOperation("createAgentWait")
	// missing is a read of a work item that is not there, known by its code (qits-4385).
	missing := func(trigger contracts.Trigger, variant, client string, read func(ctx context.Context, base, id string) error) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: trigger, State: "no entity with the given id", OperationID: "getWork", Variant: variant,
			Client: client, Consumes: []string{"code", "message"}, Exact: []string{"code"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				return read(ctx, base, op.Params["entityId"])
			}}
	}
	holder := func(trigger contracts.Trigger) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: trigger, State: "a bug ticket in detail", OperationID: "getWork",
			Variant: "(its holder)", Client: agentsProjects, Consumes: append([]string{"assignee", "assigneeType", "assigneeId"}, work...),
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				w, ok, err := (&agents.ProjectsClient{URL: base}).WorkItem(ctx, op.Params["qualifiedId"])
				if err == nil && (!ok || w.Status == "" || w.Assignee == nil || w.AssigneeType == nil || w.AssigneeID == nil || w.ProjectSlug == "") {
					err = fmt.Errorf("the work item reads %+v", w)
				}
				return err
			}}
	}
	patchOp, err := projects.Operation("an implementing ticket an agent holds and another needs", "patchWork")
	if err != nil {
		t.Fatal(err)
	}
	fromID := uuid.MustParse(patchOp.Params["agentId"])
	toID := uuid.MustParse(patchOp.Params["replacementAgentId"])
	return projects.Pact(t, "qits-workspaces-goservice", nil,
		// The agent machinery (qits-3344).
		contracts.GoldenRow{Trigger: contracts.OnOperation("renewAgentToken"), State: "a bug ticket in detail", OperationID: "getWork",
			Client: agentsProjects, Consumes: work,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				w, ok, err := (&agents.ProjectsClient{URL: base}).WorkItem(ctx, op.Params["qualifiedId"])
				if err == nil && (!ok || w.QualifiedID != op.Params["qualifiedId"] || w.ProjectSlug == "") {
					err = fmt.Errorf("the work item reads %+v", w)
				}
				return err
			}},
		missing(contracts.OnOperation("renewAgentToken"), "", agentsProjects, func(ctx context.Context, base, id string) error {
			w, ok, err := (&agents.ProjectsClient{URL: base}).WorkItem(ctx, id)
			if err == nil && ok {
				err = fmt.Errorf("the missing work item reads %+v", w)
			}
			return err
		}),
		// Who holds an item now: before its previous holder is told that it moved, and before its idle
		// agent is nudged to carry on (qits-5035).
		holder(contracts.OnEvent(agents.NameEntityAssigned)),
		holder(reconcile),
		// What a refinement session is named by, when the pass starts it (qits-4854).
		contracts.GoldenRow{Trigger: reconcile, State: "a bug ticket in detail", OperationID: "getWork", Variant: "(a refinement session's name)",
			Client: agentsProjects, Consumes: append([]string{"title", "blocked", "blockSource"}, work...),
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				w, ok, err := (&agents.ProjectsClient{URL: base}).WorkItem(ctx, op.Params["qualifiedId"])
				if err == nil && (!ok || w.Title == "" || w.Blocked == nil || w.BlockSource == nil) {
					err = fmt.Errorf("the work item reads %+v", w)
				}
				return err
			}},
		reported(contracts.OnEvent("workspace-daemon:agent-waiting"), agentsProjects,
			waitingBody{Waiting: true, Cause: "Wait", SessionID: ptr("s-1"), At: 1234, WaitingOn: ptr("release-request 42")},
			func(ctx context.Context, base, workID string) error {
				return (&agents.ProjectsClient{URL: base}).ReportWaiting(ctx, workID, agents.Waiting{Waiting: true, Cause: "Wait",
					SessionID: ptr("s-1"), At: 1234, WaitingOn: ptr("release-request 42")})
			}),
		contracts.GoldenRow{Trigger: reconcile, State: "a reported ticket", OperationID: "setWorkBlocked", Client: agentsProjects,
			Body: mustJSON(t, map[string]any{"blocked": true, "reason": blockReason}), BodyType: "application/json",
			Consumes: []string{"block.blocked"}, Exact: []string{"block.blocked"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				out, err := (&agents.ProjectsClient{URL: base}).Block(ctx, op.Params["qualifiedId"], blockReason)
				if err == nil && out != agents.Blocked {
					err = fmt.Errorf("the block answered %s", out)
				}
				return err
			}},
		contracts.GoldenRow{Trigger: reconcile, State: "a ticket with a comment", OperationID: "addWorkComment", Client: agentsProjects,
			Body: mustJSON(t, map[string]string{"body": "Blocked: " + blockReason}), BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				// qits-projects will not block the item (409), so the reason becomes a comment.
				front := refuseBlock(t, base)
				out, err := (&agents.ProjectsClient{URL: front}).Block(ctx, op.Params["qualifiedId"], blockReason)
				if err == nil && out != agents.Commented {
					err = fmt.Errorf("the block answered %s", out)
				}
				return err
			}},
		contracts.GoldenRow{Trigger: contracts.OnOperation("ensureWorkspaceContainer"), State: "every agent surface at its shipped default",
			OperationID: "getAgentConfigurationDocument", Client: "internal/lifecycle.AgentConfigurationClient.fetchOnce",
			Consumes: []string{"version", "surfaces[].configuration.surface", "surfaces[].configuration.initialPrompt"},
			Call: func(ctx context.Context, base string, _ contracts.Operation) error {
				res, err := (&lifecycle.AgentConfigurationClient{URL: base}).Fetch(ctx)
				if err == nil && (res.Document.Version < 2 || len(res.Document.Surfaces) == 0 || res.Document.Surfaces[0].Configuration.Surface == "") {
					err = fmt.Errorf("agent configuration document missing surfaces: %+v", res.Document)
				}
				return err
			}},
		// A project by its UUID: the slug for an event, for a caller's token and for a row without one.
		contracts.GoldenRow{Trigger: contracts.OnSchedule("EventTwins.fill (the slug a lifecycle event names its project by)"),
			State: "a project exists", OperationID: "getProject", Client: agentsProjects, Consumes: []string{"project.slug"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				slug, err := (&agents.ProjectsClient{URL: base}).ProjectSlug(ctx, op.Params["projectId"])
				if err == nil && slug == "" {
					err = errors.New("no slug read for the project")
				}
				return err
			}},
		contracts.GoldenRow{Trigger: contracts.OnSchedule("EventTwins.fill (the slug a lifecycle event names its project by)"),
			State: "no project with the given id", OperationID: "getProject", Client: agentsProjects,
			Consumes: []string{"message"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				slug, err := (&agents.ProjectsClient{URL: base}).ProjectSlug(ctx, op.Params["projectId"])
				if err == nil && slug != "" {
					err = fmt.Errorf("the missing project reads %s", slug)
				}
				return err
			}},
		contracts.GoldenRow{Trigger: contracts.OnSchedule("StandingAgents.reconcile"), State: "two projects exist", OperationID: "listProjects",
			Variant: "(the declared agents)", Client: agentsProjects,
			Consumes: []string{"entries[].project.slug", "entries[].project.name", "entries[].project.standingAgents"},
			Call: func(ctx context.Context, base string, _ contracts.Operation) error {
				all, err := (&agents.ProjectsClient{URL: base}).ListProjects(ctx)
				if err == nil && (len(all) != 2 || all[0].Slug == "" || all[0].Name == "") {
					err = fmt.Errorf("the projects read %+v", all)
				}
				return err
			}},
		// The work a named agent holds, which its claims are settled by. It is read by the agent's id
		// (?assigneeId=) too: no state of qits-projects gives that id as a parameter, so that has no row.
		contracts.GoldenRow{Trigger: contracts.OnSchedule("StandingAgents.reconcile"), State: "work a long-running agent holds",
			OperationID: "listProjectWork", Client: agentsProjects, Query: map[string]string{"assignee": "developer"},
			Consumes: []string{"entities[].qualifiedId", "entities[].status", "entities[].archetype", "entities[].title",
				"entities[].assignee", "entities[].assigneeType", "entities[].assigneeId",
				"entities[].tags", "entities[].needs", "entities[].blocked", "entities[].updatedAt"},
			AnyLength: []string{"entities"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				held, err := (&agents.ProjectsClient{URL: onlyByName(t, base)}).ListAssignedWork(ctx, op.Params["projectId"], developerID(t), "developer")
				if err == nil && (len(held) != 1 || held[0].QualifiedID == "" || held[0].Status == "" || held[0].Archetype == "" || held[0].Title == "") {
					err = fmt.Errorf("the assigned work reads %+v", held)
				}
				return err
			}},
		// Reassign open work items from a departing ad-hoc agent to its replacement during harness transitions (qits-6036).
		contracts.GoldenRow{Trigger: reconcile, State: "an implementing ticket an agent holds and another needs",
			OperationID: "patchWork", Client: agentsProjects,
			Body: mustJSON(t, map[string]any{
				"assigneeType":       "AGENT",
				"assigneeId":         toID.String(),
				"expectedAssigneeId": fromID.String(),
			}),
			BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				return (&agents.ProjectsClient{URL: base}).ReassignWork(ctx, op.Params["qualifiedId"], fromID, "developer", true, toID)
			}},
		// The one read of a project's id: the token's claim and the lease name a project by it (qits-4964).
		contracts.GoldenRow{Trigger: contracts.OnOperation("ensureWorkspaceContainer"), State: "two projects exist", OperationID: "listProjects",
			Variant: "(the UUID for a token and a lease)", Client: agentsProjects,
			Consumes: []string{"entries[].project.id", "entries[].project.slug"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				id, found, err := (&agents.ProjectsClient{URL: base}).ProjectID(ctx, "qits-00000001")
				if err == nil && (!found || id != op.Params["projectId"]) {
					err = fmt.Errorf("the project's id reads %q (found %v)", id, found)
				}
				return err
			}},

		// The capture's ticket and its file attachments (qits-3347, qits-5882).
		contracts.GoldenRow{Trigger: contracts.OnOperation("captureWork"), State: "a project with no work", OperationID: "createWork",
			Client: captureFiler, Consumes: []string{"qualifiedId"},
			Body: mustJSON(t, map[string]string{"archetype": "TICKET", "project": "00000000-0000-4000-8000-000000000001",
				"title": "Captured: Greeting", "impetus": "# Captured page", "ticketType": "IMPROVEMENT"}),
			BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				filed, err := (&capture.WorkFiler{URL: base}).File(ctx, op.Params["projectId"], "Captured: Greeting", "# Captured page")
				if err == nil && filed.QualifiedID == "" {
					err = fmt.Errorf("the filed ticket reads %+v", filed)
				}
				return err
			}},
		contracts.GoldenRow{Trigger: contracts.OnOperation("captureWork"), State: "a work item with an attachment", OperationID: "addWorkAttachment",
			Client: captureAttach, Consumes: []string{"id"},
			Body: mustJSON(t, map[string]string{"filename": "capture.html", "mimeType": "text/html",
				"dataBase64": "PGh0bWw+PGJvZHk+aGVsbG88L2JvZHk+PC9odG1sPg=="}),
			BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				return (&capture.WorkFiler{URL: base}).Attach(ctx, op.Params["qualifiedId"], capture.Attachment{
					Filename: "capture.html",
					MimeType: "text/html",
					Data:     []byte("<html><body>hello</body></html>"),
				})
			}},

		// The issue of a desk that waits for memory (qits-5823), with the longest text it can have (qits-5861).
		contracts.GoldenRow{Trigger: contracts.OnSchedule("lifecycle.Service.TellOfDeskWaits"), State: "a project with no work", OperationID: "createWork",
			Variant: "(an issue)", Client: agentsProjects, Consumes: []string{"qualifiedId"},
			Body: mustJSON(t, map[string]string{"archetype": "ISSUE", "project": "00000000-0000-4000-8000-000000000001",
				"title": deskTitle, "description": deskText}),
			BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := (&agents.ProjectsClient{URL: base}).OpenIssue(ctx, op.Params["projectId"], deskTitle, deskText)
				return err
			}},
		contracts.GoldenRow{Trigger: contracts.OnSchedule("lifecycle.Service.TellOfDeskWaits"), State: "two projects with open issues", OperationID: "listWork",
			Client: agentsProjects, Consumes: []string{"entities[].title", "entities[].qualifiedId"},
			Call: func(ctx context.Context, base string, _ contracts.Operation) error {
				id, err := (&agents.ProjectsClient{URL: base}).FindOpenIssue(ctx, "Decide the retention of the logs")
				if err == nil && id == "" {
					err = errors.New("the issue is not found by its title")
				}
				return err
			}},
		contracts.GoldenRow{Trigger: contracts.OnSchedule("lifecycle.Service.TellOfDeskWaits"), State: "a project with an open issue", OperationID: "setWorkStatus",
			Client: agentsProjects,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				var ask struct{ Reason string }
				if err := json.Unmarshal(op.Body, &ask); err != nil {
					return err
				}
				return (&agents.ProjectsClient{URL: base}).ResolveIssue(ctx, op.Params["qualifiedId"], ask.Reason)
			}},

		// The waits (qits-3346).
		contracts.GoldenRow{Trigger: waitCreated, State: "a bug ticket in detail", OperationID: "getWork", Variant: "(waits)",
			Client: waitsProjects, Consumes: append([]string{"updatedAt"}, work...),
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				w, ok, err := (&waits.ProjectsClient{URL: base, ProjectID: known}).FindWorkItem(ctx, op.Params["qualifiedId"])
				if err == nil && (!ok || w.QualifiedID != op.Params["qualifiedId"] || w.ProjectSlug == "") {
					err = fmt.Errorf("the work item reads %+v", w)
				}
				return err
			}},
		contracts.GoldenRow{Trigger: waitCreated, State: "a bug ticket in detail", OperationID: "getWork", Variant: "(a wait's subject)",
			Client: waitsProjects, Consumes: []string{"qualifiedId", "status", "updatedAt"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r, err := (&waits.HTTPResolver{ProjectsURL: base}).Resolve(ctx, apigen.WaitSubjectKindWorkItem.String(), op.Params["qualifiedId"])
				if err == nil && (r == nil || r.SubjectQualifiedID != op.Params["qualifiedId"] || r.State == "" || r.StateAt == nil) {
					err = fmt.Errorf("the subject resolves to %+v", r)
				}
				return err
			}},
		missing(waitCreated, "(waits)", waitsProjects, func(ctx context.Context, base, id string) error {
			w, ok, err := (&waits.ProjectsClient{URL: base}).FindWorkItem(ctx, id)
			if err == nil && ok {
				err = fmt.Errorf("the missing work item reads %+v", w)
			}
			return err
		}),
		missing(waitCreated, "(a wait's subject)", waitsProjects, func(ctx context.Context, base, id string) error {
			return noSubject((&waits.HTTPResolver{ProjectsURL: base}).Resolve(ctx, apigen.WaitSubjectKindWorkItem.String(), id))
		}),
		contracts.GoldenRow{Trigger: contracts.OnOperation("createWait"), State: "the archetype registry", OperationID: "listWorkArchetypes",
			Variant: "(a wait on a work item)", Client: waitsProjects, Consumes: []string{"archetypes[].archetype", "archetypes[].lifecycle"},
			AnyLength: []string{"archetypes[].lifecycle"},
			Call: func(ctx context.Context, base string, _ contracts.Operation) error {
				all, err := (&waits.ProjectsClient{URL: base}).Lifecycles(ctx)
				if err == nil && len(all["EPIC"]) == 0 {
					err = fmt.Errorf("the lifecycles read %v", all)
				}
				return err
			}},
		reported(waitCreated, waitsProjects,
			waitingBody{Waiting: true, Cause: "Wait", SessionID: ptr("s-1"), At: 1234, WaitingOn: ptr("ci-run 7")},
			func(ctx context.Context, base, workID string) error {
				return (&waits.ProjectsClient{URL: base}).ReportWaiting(ctx, workID, waits.Waiting{Waiting: true, Cause: "Wait",
					SessionID: ptr("s-1"), At: 1234, WaitingOn: ptr("ci-run 7")})
			}),
	)
}

// longestDeskIssue is the issue of a desk that waits for memory whose names, number and reason are as long as they can be.
func longestDeskIssue() (title, text string) {
	project, node, why := strings.Repeat("p", 40), strings.Repeat("n", 255), "no space available: "+strings.Repeat("10240 MiB were asked for. ", 80)
	row := store.Workspace{ID: math.MaxInt64, RepositoryProject: &project, Node: &node, RuntimeError: &why}
	return lifecycle.DeskIssueTitle(row, store.DeskTrouble{Kind: "MEMORY", Since: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}), lifecycle.DeskIssueText(row, "MEMORY")
}

// developerID is the id the recording gives the agent "developer". It is read
// there: qits-projects numbers its recorded ids anew when a field goes (qits-4935).
func developerID(t *testing.T) uuid.UUID {
	t.Helper()
	raw, err := projectsgoldenmasters.FS.ReadFile("golden-masters/work-a-long-running-agent-holds/listProjectWork.json")
	if err != nil {
		t.Fatal(err)
	}
	var recorded struct {
		Entities []struct {
			Assignee   string    `json:"assignee"`
			AssigneeID uuid.UUID `json:"assigneeId"`
		} `json:"entities"`
	}
	if err := json.Unmarshal(raw, &recorded); err != nil {
		t.Fatal(err)
	}
	for _, e := range recorded.Entities {
		if e.Assignee == "developer" && e.AssigneeID != uuid.Nil {
			return e.AssigneeID
		}
	}
	t.Fatal("the recording names no work that the agent developer holds")
	return uuid.Nil
}

// onlyByName is a front of the mock qits-projects at base that answers the list by an agent's id with no
// items, and passes every other request on: one call reads both lists, and a row is one request.
func onlyByName(t *testing.T, base string) string {
	target, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("assigneeId") {
			_, _ = w.Write([]byte(`{"entities":[]}`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// waitingBody is the agent-waiting report as this service sends it (agents.Waiting, waits.Waiting).
type waitingBody struct {
	Waiting   bool    `json:"waiting"`
	Cause     string  `json:"cause"`
	SessionID *string `json:"sessionId"`
	At        int64   `json:"at"`
	WaitingOn *string `json:"waitingOn,omitempty"`
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// refuseBlock is a front of the mock qits-projects at base that refuses a block (409), as
// qits-projects does for an item it will not block, and passes every other request on.
func refuseBlock(t *testing.T, base string) string {
	target, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/blocked") {
			http.Error(w, `{"message":"not blocked"}`, http.StatusConflict)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}
