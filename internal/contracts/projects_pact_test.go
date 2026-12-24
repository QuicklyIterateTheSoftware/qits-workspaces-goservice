package contracts_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/contracts"
	projectsgoldenmasters "qits.wohlben.eu/qits-projects-goservice-golden-masters"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/capture"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// The client sites of the calls to qits-projects, as the call guard names them.
const (
	agentsProjects = "internal/agents.ProjectsClient.do"
	captureFiler   = "internal/capture.WorkFiler.File"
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
	// projectId is not read when it is not there: the project is known by its slug (qits-4935), whose
	// UUID the list of projects gives (its own rows below).
	work := []string{"id", "qualifiedId", "status", "archetype", "projectSlug"}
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
	reconcile := contracts.OnSchedule("AgentService.reconcile")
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
				w, ok, err := (&agents.ProjectsClient{URL: withProjects(t, base)}).WorkItem(ctx, op.Params["qualifiedId"])
				if err == nil && (!ok || w.Status == "" || w.Assignee == nil || w.AssigneeType == nil || w.AssigneeID == nil || w.ProjectID != projectID) {
					err = fmt.Errorf("the work item reads %+v", w)
				}
				return err
			}}
	}
	return projects.Pact(t, "qits-workspaces-goservice", nil,
		// The agent machinery (qits-3344).
		contracts.GoldenRow{Trigger: contracts.OnOperation("dispatchAgent"), State: "a bug ticket in detail", OperationID: "getWork",
			Client: agentsProjects, Consumes: work,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				w, ok, err := (&agents.ProjectsClient{URL: withProjects(t, base)}).WorkItem(ctx, op.Params["qualifiedId"])
				if err == nil && (!ok || w.QualifiedID != op.Params["qualifiedId"] || w.ID == "" || w.ProjectID != projectID) {
					err = fmt.Errorf("the work item reads %+v", w)
				}
				return err
			}},
		missing(contracts.OnOperation("dispatchAgent"), "", agentsProjects, func(ctx context.Context, base, id string) error {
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
				w, ok, err := (&agents.ProjectsClient{URL: withProjects(t, base)}).WorkItem(ctx, op.Params["qualifiedId"])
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
		contracts.GoldenRow{Trigger: contracts.OnSchedule("EventTwins.fill (the slug a lifecycle event names its project by)"),
			State: "two projects exist", OperationID: "listProjects", Variant: "(agents)", Client: agentsProjects,
			Consumes: []string{"entries[].project.id", "entries[].project.slug"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				slugs, err := (&agents.ProjectsClient{URL: base}).ProjectSlugs(ctx)
				if err == nil && slugs[op.Params["projectId"]] == "" {
					err = fmt.Errorf("the slugs read %v", slugs)
				}
				return err
			}},

		// The capture's ticket (qits-3347).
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

		// The waits (qits-3346).
		contracts.GoldenRow{Trigger: waitCreated, State: "a bug ticket in detail", OperationID: "getWork", Variant: "(waits)",
			Client: waitsProjects, Consumes: append([]string{"updatedAt"}, work...),
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				w, ok, err := (&waits.ProjectsClient{URL: withProjects(t, base)}).FindWorkItem(ctx, op.Params["qualifiedId"])
				if err == nil && (!ok || w.QualifiedID != op.Params["qualifiedId"] || w.ProjectID != projectID) {
					err = fmt.Errorf("the work item reads %+v", w)
				}
				return err
			}},
		contracts.GoldenRow{Trigger: waitCreated, State: "a bug ticket in detail", OperationID: "getWork", Variant: "(a wait's subject)",
			Client: waitsProjects, Consumes: []string{"id", "qualifiedId", "status", "updatedAt"},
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
		contracts.GoldenRow{Trigger: contracts.OnSchedule("EventTwins.fill (the slug a lifecycle event names its project by)"),
			State: "two projects exist", OperationID: "listProjects", Variant: "(waits)", Client: waitsProjects,
			Consumes: []string{"entries[].project.id", "entries[].project.slug"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				if slug := (&waits.ProjectsClient{URL: base}).ProjectSlug(ctx, op.Params["projectId"]); slug == op.Params["projectId"] {
					return errors.New("no slug read for the project")
				}
				return nil
			}},
	)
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

// withProjects is a front that answers the list of projects itself, which has its own pact rows, and
// hands everything else to base.
func withProjects(t *testing.T, base string) string {
	target, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/projects/api/projects" {
			_, _ = fmt.Fprintf(w, `{"entries":[{"project":{"id":%q,"slug":"contract-00000001"}}]}`, projectID)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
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
