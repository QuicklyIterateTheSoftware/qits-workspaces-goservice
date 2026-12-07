// Package contracts_test holds this service to the platform's contract
// tooling (qits-integrations-golib contracts), as the Java service holds its
// own: the consumers' published pacts, the golden masters, the OpenAPI
// document, this service's own consumer pacts and the call guard. The
// service declares; the library does the work.
package contracts_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"
	eventsgoldenmasters "qits.wohlben.eu/qits-events-golden-masters"
	"qits.wohlben.eu/qits-eventstream-golib"
	idpgoldenmasters "qits.wohlben.eu/qits-idp-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/health"
	systemgoldenmasters "qits.wohlben.eu/qits-system-golden-masters"
	"qits.wohlben.eu/qits-system-golib/leasepact"
	"qits.wohlben.eu/qits-system-golib/targetevents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	bt "qits.wohlben.eu/qits-workspaces-goservice/internal/branches/branchestest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/server"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

func TestMain(m *testing.M) {
	bt.IsolateGit()
	testkit.Main(m)
}

// TestConsumerPacts verifies the pacts the consumers PUBLISHED for the
// provider .config/qits/release.yml names (qits-workspaces-service, the Java
// service's repository, whose place this service takes): every deployed and
// rollback version.
func TestConsumerPacts(t *testing.T) {
	p := newFront(t)
	// The verifier waits 10 s at most for a state; the first one starts the embedded Postgres,
	// which can take longer, so it starts here.
	if _, err := p.setUp(t, "a configured workspace image"); err != nil {
		t.Fatal(err)
	}
	handlers := models.StateHandlers{}
	for name := range goldenIndex(t).slugs {
		handlers[name] = func(setUp bool, _ models.ProviderState) (models.ProviderStateResponse, error) {
			if !setUp {
				return nil, nil
			}
			params, err := p.setUp(t, name)
			return models.ProviderStateResponse(params), err
		}
	}
	contracts.Verify(t, contracts.Options{Request: provider.VerifyRequest{
		ProviderBaseURL: p.url,
		StateHandlers:   handlers,
		RequestFilter: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				p.prepare(r)
				next.ServeHTTP(w, r)
			})
		},
	}})
}

// TestOpenAPI keeps docs/openapi.yml in step with the routes. The routes Java
// hides from its document (api.Route.Hidden) are left out of it here too.
func TestOpenAPI(t *testing.T) {
	b := newBackend(t, testkit.NewIdp(t), false)
	contracts.CheckOpenAPI(t, contracts.OpenAPIOptions{
		Register: func(m contracts.Mux) { server.Register(api.Documented(m), b.deps, &health.Registry{}, api.Tables...) },
	})
}

// ownPacts are this service's calls to other services, built from the
// providers' golden masters (their modules in go.mod): the libraries' kits
// (auth, eventstream with the lifecycle's durable listeners, the leases
// client) and the workspace tokens the lifecycle mints at qits-idp.
func ownPacts(t *testing.T) []contracts.ConsumerPact {
	return []contracts.ConsumerPact{
		contracts.IdpPact(t, idpgoldenmasters.FS, contracts.IdpCalls{Discover: auth.PactDiscover, JWKS: auth.PactJWKS, Mint: auth.PactMint}),
		contracts.EventsPact(t, eventsgoldenmasters.FS, contracts.EventsCalls{
			Publish: eventstream.PactPublish, Body: eventstream.PactEventBody,
			Newest: eventstream.PactNewest, After: eventstream.PactAfter, PageSize: eventstream.PactPageSize,
			Listeners: []contracts.CatchUpListener{
				{ConsumerID: lifecycle.LeaseListenerID, Names: []string{targetevents.NameTargetLeaseChanged}},
				{ConsumerID: lifecycle.LoginListenerID, Names: []string{targetevents.NameTargetLoginChanged}},
				{ConsumerID: agents.DeskMentionsID, Names: []string{agents.NameEntityCommented}},
				{ConsumerID: waits.ListenerID, Names: []string{"*"}},
			},
		}),
		systemPact(t),
		tokensPact(t),
		lookbackPact(t),
		projectsPact(t),
	}
}

// lookbackPact is a declared wait's look-back (qits-3346, Java EventsLogPactTest): the recent
// events of one name, read through qits-events' list API from a time on, oldest first.
func lookbackPact(t *testing.T) contracts.ConsumerPact {
	const name = "DeploymentActive"
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	events := contracts.MustReadGoldenMasters(t, eventsgoldenmasters.FS, "qits-events-service")
	return events.Pact(t, "qits-workspaces-goservice", nil, contracts.GoldenRow{
		Trigger: contracts.OnOperation("createAgentWait"), State: "DeploymentActive events to catch up on",
		OperationID: "listEvents", Variant: "(the look-back of one event name)", Client: "internal/waits.EventsLog.Since",
		Query:    map[string]string{"order": "asc", "name": name, "since": "2026-01-01T00:00:00Z", "limit": "200"},
		Consumes: []string{"events[].id", "events[].name", "events[].occurredAt", "events[].payload"},
		Call: func(ctx context.Context, base string, _ contracts.Operation) error {
			frames, err := (&waits.EventsLog{URL: base, HTTP: http.DefaultClient}).Since(ctx, name, since)
			switch {
			case err != nil:
				return err
			case len(frames) == 0:
				return errors.New("the look-back read no event")
			case frames[0].Name != name || frames[0].OccurredAt == nil || !frames[0].OccurredAt.Equal(since):
				return fmt.Errorf("the look-back read %+v", frames[0])
			}
			return nil
		},
	})
}

// The calls the lifecycle makes through the leases client (qits-3341).
var leaseCalls = []leasepact.Call{
	leasepact.CreateLease, leasepact.GetLease, leasepact.EndLease, leasepact.ListLeases,
	leasepact.RefreshLease, leasepact.PurgeWorkVolume, leasepact.ListTargets,
}

// systemPact is the lifecycle's calls to qits-system, by what makes them.
func systemPact(t *testing.T) contracts.ConsumerPact {
	var (
		start     = contracts.OnOperation("ensureWorkspaceContainer")
		stop      = contracts.OnOperation("stopWorkspaceContainer")
		remove    = contracts.OnOperation("deleteWorkspaceContainer")
		reconcile = contracts.OnSchedule("TargetLeaseEvents.reconcile")
		sweep     = contracts.OnSchedule("StaleResolverSweep.sweep")
		logins    = contracts.OnSchedule("TargetLoginEvents.reconcile")
	)
	return leasepact.Pact(t, systemgoldenmasters.FS,
		leasepact.Row{Trigger: start, State: leasepact.QueuedWorkspaceLease, Call: leasepact.CreateLease},
		leasepact.Row{Trigger: start, State: leasepact.QueuedWorkspaceLease, Call: leasepact.GetLease},
		leasepact.Row{Trigger: reconcile, State: leasepact.QueuedWorkspaceLease, Call: leasepact.ListLeases},
		leasepact.Row{Trigger: reconcile, State: leasepact.RunningWorkspaceLease, Call: leasepact.ListLeases},
		leasepact.Row{Trigger: reconcile, State: leasepact.RunningWorkspaceLease, Call: leasepact.GetLease},
		leasepact.Row{Trigger: stop, State: leasepact.QueuedWorkspaceLease, Call: leasepact.EndLease, Reason: "stop-container by alice"},
		leasepact.Row{Trigger: stop, State: leasepact.RunningWorkspaceLease, Call: leasepact.EndLease, Reason: "stop-container by alice"},
		leasepact.Row{Trigger: remove, State: leasepact.RunningWorkspaceLease, Call: leasepact.EndLease, Reason: "delete-container by alice"},
		leasepact.Row{Trigger: remove, State: leasepact.RunningWorkspaceLease, Call: leasepact.GetLease},
		leasepact.Row{Trigger: remove, State: leasepact.UnusedWorkspaceWorkVolume, Call: leasepact.PurgeWorkVolume},
		leasepact.Row{Trigger: sweep, State: leasepact.RunningWorkspaceLease, Call: leasepact.ListLeases},
		leasepact.Row{Trigger: sweep, State: leasepact.RunningWorkspaceLease, Call: leasepact.RefreshLease},
		leasepact.Row{Trigger: logins, State: leasepact.DeclaredTarget, Call: leasepact.ListTargets},
	)
}

// tokensPact is the lifecycle's own calls to qits-idp (TokenClient): the
// workspace token a start mints, its delete, and the list the commission
// reconcile reads.
func tokensPact(t *testing.T) contracts.ConsumerPact {
	idp := contracts.MustReadGoldenMasters(t, idpgoldenmasters.FS, "qits-idp-service")
	basic := map[string]string{"Authorization": "{authorization}"}
	client := func(op contracts.Operation) (*lifecycle.TokenClient, error) {
		id, secret, err := basicCredential(op.Params["authorization"])
		return &lifecycle.TokenClient{ClientID: id, ClientSecret: secret, HTTP: http.DefaultClient}, err
	}
	deleted := func(variant, state string) contracts.GoldenRow {
		return contracts.GoldenRow{
			Trigger: contracts.OnOperation("deleteWorkspaceContainer"), State: state, OperationID: "deleteToken", Variant: variant,
			Client: "internal/lifecycle.TokenClient.Delete", RequestHeaders: basic,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := client(op)
				if err != nil {
					return err
				}
				c.IdpURL = base + "/idp"
				c.Delete(ctx, op.Params["tokenId"])
				return nil
			},
		}
	}
	return idp.Pact(t, "qits-workspaces-goservice", nil,
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("ensureWorkspaceContainer"), State: "a workspace's token being commissioned to push nothing",
			OperationID: "commissionToken", Client: "internal/lifecycle.TokenClient.commissionOnce", RequestHeaders: basic,
			Consumes: []string{"tokenId", "token", "subject"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := client(op)
				if err != nil {
					return err
				}
				c.IdpURL = base + "/idp"
				row, err := strconv.ParseInt(op.Params["workspaceId"], 10, 64)
				if err != nil {
					return err
				}
				tok, err := c.Commission(ctx, row, op.Params["projectId"])
				if err == nil && (tok.ID == "" || tok.Value == "") {
					err = errors.New("the commissioned token names no id or value")
				}
				return err
			},
		},
		agentMinted("(its branch)", "an agent's token being commissioned", true),
		agentMinted("(no branch)", "an agent's token being commissioned to push nothing", false),
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("dispatchAgent"), State: "an agent's token whose stated Git refs are refused",
			OperationID: "commissionToken", Variant: "(refs refused)", Client: "internal/lifecycle.TokenClient.commissionOnce",
			RequestHeaders: basic,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := client(op)
				if err != nil {
					return err
				}
				c.IdpURL = base + "/idp"
				_, err = c.CommissionAgentWith(ctx, op.Params["agentId"], op.Params["projectId"], []string{op.Params["refusedGitRef"]})
				if err == nil || !strings.Contains(err.Error(), "answered 400") {
					return fmt.Errorf("a refused Git ref is not answered 400: %v", err)
				}
				return nil
			},
		},
		deleted("(a held token)", "a commissioned token"),
		deleted("(a token already gone)", "no commissioned token with the given id"),
		contracts.GoldenRow{
			Trigger: contracts.OnSchedule("CommissionReconciler.reapWorkspaceTokens"), State: "a commissioned token",
			OperationID: "listTokens", Client: "internal/lifecycle.TokenClient.List", RequestHeaders: basic,
			Consumes: []string{"$[*].tokenId", "$[*].contextKind", "$[*].contextId", "$[*].createdAt"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := client(op)
				if err != nil {
					return err
				}
				c.IdpURL = base + "/idp"
				list, err := c.List(ctx)
				if err == nil && len(list) == 0 {
					err = errors.New("the token list is empty")
				}
				return err
			},
		},
	)
}

// agentMinted is the agent token a dispatch mints (qits-3344): its branch's
// refs, or none.
func agentMinted(variant, state string, refs bool) contracts.GoldenRow {
	return contracts.GoldenRow{
		Trigger: contracts.OnOperation("dispatchAgent"), State: state, OperationID: "commissionToken", Variant: variant,
		Client: "internal/lifecycle.TokenClient.commissionOnce", RequestHeaders: map[string]string{"Authorization": "{authorization}"},
		Consumes: []string{"tokenId", "token", "subject"},
		Call: func(ctx context.Context, base string, op contracts.Operation) error {
			id, secret, err := basicCredential(op.Params["authorization"])
			if err != nil {
				return err
			}
			c := &lifecycle.TokenClient{IdpURL: base + "/idp", ClientID: id, ClientSecret: secret, HTTP: http.DefaultClient}
			var gitRefs []string
			if refs {
				gitRefs = []string{op.Params["gitRef"], op.Params["gitRef"] + "-*"}
			}
			tok, err := c.CommissionAgent(ctx, op.Params["agentId"], op.Params["projectId"], gitRefs)
			if err == nil && (tok.ID == "" || tok.Value == "" || tok.Subject == "") {
				err = errors.New("the agent's token names no id, value or subject")
			}
			return err
		},
	}
}

// basicCredential is the client id and secret of an HTTP Basic authorization.
func basicCredential(authorization string) (string, string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(authorization, "Basic "))
	if err != nil {
		return "", "", err
	}
	id, secret, ok := strings.Cut(string(raw), ":")
	if !ok {
		return "", "", fmt.Errorf("no client id and secret in %q", authorization)
	}
	return id, secret, nil
}

func TestOwnPacts(t *testing.T) {
	for _, p := range ownPacts(t) {
		p.Run(t)
	}
}

// TestEveryCallHasAPact fails when the code makes a call no pact covers.
func TestEveryCallHasAPact(t *testing.T) {
	contracts.Libraries = append(contracts.Libraries, leasepact.Library(leaseCalls...))
	contracts.Guard(t, contracts.GuardOptions{Pacts: ownPacts(t), Excluded: map[string]string{
		"internal/daemonhost.Client.Do": "the calls into a workspace daemon (the lifecycle's cleanup check, qits-3341; " +
			"the agent calls of qits-3344: start, turn, yield, entity, interrupt, cleanup check and remove; the session restore's POST agent-worktrees/{agentId}/session-files, " +
			"transcripthost.DaemonUpload, qits-3345): qits-workspace-daemon publishes its golden masters for maven and npm " +
			"only. qits-workspace-daemon-rr-337 (qits-3348) adds the Go module; the pact replaces this exclusion once it is released",
		// The drain (qits-3350): temporary, goes with the Java service at the cutover, qits-3336.
		"internal/drain.Drain.ask": "the drain's merged lists: the caller's own request, sent to the Java " +
			"qits-workspaces-service unchanged (as are its forwards). No pact: the Java service is being retired, and " +
			"the drain goes with it (qits-3336)",
		"internal/drain.Drain.openStream": "the drain's fan-in of the Java service's global event stream, with the " +
			"caller's own headers. No pact: the Java service is being retired, and the drain goes with it (qits-3336)",
		"internal/drain.Drain.javaAgentState": "the drain asks the Java service whether a work item has a live agent " +
			"(GET agent-dispatches/references) before a dispatch. No pact: the Java service is being retired, and the " +
			"drain goes with it (qits-3336)",
		"internal/drain.Toggle.ask": "the toggle workspaces-go at qits-toggles (GET /toggles/api/toggle/{slug}/boolean): " +
			"qits-toggles publishes no Go golden masters yet: qits-toggles-service-rr-24 (qits-3348) adds them. The toggle " +
			"and its reader go at the cutover, qits-3336",
		"internal/waits.getRun": "a wait's CI run at qits-ci (GET /ci/api/runs/{id}, qits-3346): qits-ci publishes " +
			"its golden masters for maven and npm only. qits-ci-service-rr-512 (qits-3348) adds the Go module; the " +
			"pact row replaces this exclusion once it is released",
	}})
}
