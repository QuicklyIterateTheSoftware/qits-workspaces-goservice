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
	projectsgoldenmasters "qits.wohlben.eu/qits-projects-golden-masters"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/capture"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// The client sites of the calls to qits-projects, as the call guard names them.
const (
	repositoryClient = "internal/lifecycle.RepositoryClient.Find"
	agentsProjects   = "internal/agents.ProjectsClient.do"
	captureFiler     = "internal/capture.WorkFiler.File"
	waitsProjects    = "internal/waits.doJSON"
)

// blockReason is the reason the agent reconcile blocks a ticket with (Java's pact row).
const blockReason = "Its workspace did not come up 3 times in a row with the same cause"

// projectsPact is this service's calls to qits-projects, built from its golden masters
// (qits.<domain>/qits-projects-golden-masters, qits-3362), the rows of the Java service's pact
// (pacts/qits-workspaces-service_qits-projects-service.json). A request body is the one this
// service sends.
func projectsPact(t *testing.T) contracts.ConsumerPact {
	projects := contracts.MustReadGoldenMasters(t, projectsgoldenmasters.FS, "qits-projects-service")
	work := []string{"id", "qualifiedId", "status", "archetype", "projectId"}
	repository := []string{"repository.id", "repository.name", "repository.projectId", "repository.mainBranch"}
	find := func(trigger contracts.Trigger, state, variant string, found bool) contracts.GoldenRow {
		row := contracts.GoldenRow{Trigger: trigger, State: state, OperationID: "getRepository", Variant: variant,
			Client: repositoryClient,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r, ok, err := (&lifecycle.RepositoryClient{URL: base}).Find(ctx, op.Params["repositoryId"])
				switch {
				case err != nil:
					return err
				case ok != found:
					return fmt.Errorf("found %v, want %v", ok, found)
				case found && (r.ID != op.Params["repositoryId"] || r.Name == "" || r.ProjectID == "" || r.MainBranch == ""):
					return fmt.Errorf("the repository reads %+v", r)
				}
				return nil
			}}
		if found {
			row.Consumes = repository
		}
		return row
	}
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
	branchPushed := contracts.OnEvent("workspace-daemon:agent-branch-pushed")
	waitCreated := contracts.OnOperation("createAgentWait")
	return projects.Pact(t, "qits-workspaces-goservice", nil,
		// The lifecycle's repository lookup.
		find(contracts.OnOperation("createAgent"), "a repository exists", "", true),
		find(contracts.OnOperation("dispatchAgent"), "a repository exists", "", true),
		find(contracts.OnOperation("dispatchAgent"), "no repository with the given id", "(unknown)", false),
		find(contracts.OnOperation("captureWork"), "a repository exists", "", true),
		find(branchPushed, "a repository exists", "", true),

		// The agent machinery (qits-3344).
		contracts.GoldenRow{Trigger: contracts.OnOperation("dispatchAgent"), State: "a bug ticket in detail", OperationID: "getWork",
			Client: agentsProjects, Consumes: work,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				w, ok, err := (&agents.ProjectsClient{URL: base}).WorkItem(ctx, op.Params["qualifiedId"])
				if err == nil && (!ok || w.QualifiedID != op.Params["qualifiedId"] || w.ID == "" || w.ProjectID == "") {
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
		contracts.GoldenRow{Trigger: branchPushed, State: "a project with 3 repositories", OperationID: "listProjectRepositories",
			Client: agentsProjects, Consumes: []string{"entries[].repository.id", "entries[].repository.name",
				"entries[].repository.projectId", "entries[].repository.mainBranch"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				list, err := (&agents.ProjectsClient{URL: base}).Repositories(ctx, op.Params["projectId"])
				if err == nil && (len(list) == 0 || list[0].ID == "" || list[0].Name == "") {
					err = fmt.Errorf("the repositories read %+v", list)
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
			Client: captureFiler, Consumes: []string{"id", "qualifiedId"},
			Body: mustJSON(t, map[string]string{"archetype": "TICKET", "project": "00000000-0000-4000-8000-000000000001",
				"title": "Captured: Greeting", "impetus": "# Captured page", "ticketType": "IMPROVEMENT"}),
			BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				filed, err := (&capture.WorkFiler{URL: base}).File(ctx, op.Params["projectId"], "Captured: Greeting", "# Captured page")
				if err == nil && (filed.ID == "" || filed.QualifiedID == "") {
					err = fmt.Errorf("the filed ticket reads %+v", filed)
				}
				return err
			}},

		// The waits (qits-3346).
		contracts.GoldenRow{Trigger: waitCreated, State: "a bug ticket in detail", OperationID: "getWork", Variant: "(waits)",
			Client: waitsProjects, Consumes: append([]string{"updatedAt"}, work...),
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				w, ok, err := (&waits.ProjectsClient{URL: base}).FindWorkItem(ctx, op.Params["qualifiedId"])
				if err == nil && (!ok || w.QualifiedID != op.Params["qualifiedId"]) {
					err = fmt.Errorf("the work item reads %+v", w)
				}
				return err
			}},
		contracts.GoldenRow{Trigger: waitCreated, State: "a bug ticket in detail", OperationID: "getWork", Variant: "(a wait's subject)",
			Client: waitsProjects, Consumes: append([]string{"updatedAt"}, work...),
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r, err := (&waits.HTTPResolver{ProjectsURL: base}).Resolve(ctx, waits.KindWorkItem, op.Params["qualifiedId"], op.Params["projectId"])
				if err == nil && (r == nil || r.SubjectQualifiedID != op.Params["qualifiedId"] || r.State == "" || r.StateAt == nil) {
					err = fmt.Errorf("the subject resolves to %+v", r)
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
		contracts.GoldenRow{Trigger: waitCreated, State: "a project with release requests in every state", OperationID: "getProjectReleaseRequest",
			Client: waitsProjects, Consumes: []string{"request.id", "request.qualifiedId", "request.state", "request.updatedAt", "request.detail"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r, err := (&waits.HTTPResolver{ProjectsURL: base}).Resolve(ctx, waits.KindReleaseRequest, op.Params["requestQualifiedId"], op.Params["projectId"])
				if err == nil && (r == nil || r.SubjectID != op.Params["requestId"] || r.State == "" || r.StateAt == nil) {
					err = fmt.Errorf("the release request resolves to %+v", r)
				}
				return err
			}},
		contracts.GoldenRow{Trigger: waitCreated, State: "branch ticket/qits-9001 is RELEASED in qits-demo-service", OperationID: "getBranchDeliveries",
			// The recorded query, the branch alone: the state's project id is a fresh row on every run,
			// so a literal project= binds an id the state never promised (the frozen example 404s at
			// the provider, qits-3422). The resolver leaves project out when it has none.
			Client: waitsProjects,
			Consumes: []string{"everywhere", "deliveries[].repository", "deliveries[].step", "deliveries[].qualifiedId",
				"deliveries[].runId", "deliveries[].changedAt"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r, err := (&waits.HTTPResolver{ProjectsURL: base}).Resolve(ctx, waits.KindBranch, "ticket/qits-9001", "")
				if err == nil && (r == nil || r.Branch == nil || r.Branch.Everywhere == "" || len(r.Branch.Deliveries) == 0) {
					err = fmt.Errorf("the branch resolves to %+v", r)
				}
				return err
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
