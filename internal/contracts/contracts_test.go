// Package contracts_test holds this service to the platform's contract
// tooling (qits-integrations-golib contracts), as the Java service holds its
// own: the consumers' published pacts, the golden masters, the OpenAPI
// document, this service's own consumer pacts and the call guard. The
// service declares; the library does the work.
package contracts_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"
	certificatesgoldenmasters "qits.wohlben.eu/qits-certificates-golden-masters"
	egressgoldenmasters "qits.wohlben.eu/qits-egress-golden-masters"
	eventsgoldenmasters "qits.wohlben.eu/qits-events-golden-masters"
	"qits.wohlben.eu/qits-eventstream-golib"
	idpgoldenmasters "qits.wohlben.eu/qits-idp-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-integrations-golib/toggles"
	systemgoldenmasters "qits.wohlben.eu/qits-system-golden-masters"
	"qits.wohlben.eu/qits-system-golib/leasepact"
	"qits.wohlben.eu/qits-system-golib/targetevents"
	togglesgoldenmasters "qits.wohlben.eu/qits-toggles-golden-masters"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	bt "qits.wohlben.eu/qits-workspaces-goservice/internal/branches/branchestest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/certificate"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/egress"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/readableids"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/server"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

func TestMain(m *testing.M) {
	bt.IsolateGit()
	contracts.RoleFindingsFail = true
	testkit.Main(m)
}

// TestConsumerPacts verifies the pacts the consumers PUBLISHED for the
// provider .config/qits/release.yml names (qits-workspaces-goservice, this
// repository): every deployed and rollback version.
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
	contracts.Verify(t, contracts.Options{Golden: golden(t, p), Request: provider.VerifyRequest{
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

// TestOpenAPI keeps docs/openapi.yml in step with every route, also those Java hid from its
// document (api.Route.Hidden): they name their callers there.
func TestOpenAPI(t *testing.T) {
	b := newBackend(t, testkit.NewIdp(t), false)
	contracts.CheckOpenAPI(t, contracts.OpenAPIOptions{
		Register: func(m contracts.Mux) { server.Register(m, b.deps, &health.Registry{}) },
	})
}

// TestRoles holds the roles docs/openapi.yml names to the running service. A role alone is minted
// with what its real token carries: the desk's its project, an agent's the subject the states
// commission, with the project of the state's agents: sessions answer only within it (qits-4739).
func TestRoles(t *testing.T) {
	p := newFront(t)
	agentProject := projectAgentProject
	// The refusals are asked before the check sets a state up.
	if _, err := p.setUp(t, "a configured workspace image"); err != nil {
		t.Fatal(err)
	}
	contracts.CheckRoles(t, contracts.RolesOptions{
		Golden: contracts.GoldenOptions{BaseURL: p.url, Setup: func(t *testing.T, state string) map[string]any {
			params, err := p.setUp(t, state)
			if err != nil {
				t.Fatal(err)
			}
			agentProject = projectAgentProject
			if state == "a resolved workspace slot with an archived agent session" {
				agentProject = projectID
			}
			return params
		}},
		Authorization: func(t *testing.T, roles ...string) string {
			claims := map[string]any{"sub": contractCaller, "project": projectID, "credential_type": "cli"}
			if slices.Equal(roles, []string{api.Agent}) {
				claims["context_kind"], claims["project"] = "project-agent", agentProject
			}
			return "Bearer " + p.idp.MintWith(t, claims, roles...)
		},
		Exceptions: map[string]string{
			// The route admits the desk for its reads; the handler refuses the rest, once it found the agent.
			"writeAgentDaemon qits:desk":       "the agent proxy refuses a desk's write itself, after the 404 of an unknown agent",
			"writeAgentDaemon qits:desk-admin": "the agent proxy refuses a desk's write itself, after the 404 of an unknown agent",
			"uploadAgentImage qits:desk":       "the agent proxy refuses a desk's write itself, after the 404 of an unknown agent",
			"uploadAgentImage qits:desk-admin": "the agent proxy refuses a desk's write itself, after the 404 of an unknown agent",
			// A person holds an ad-hoc lease; a token with the agent role alone is an agent's.
			"claimAdhocLease qits:agent":        "only the lease's holder claims it, with their own sign-in",
			"reportAdhocLease qits:agent":       "only the lease's holder reports on it, with their own sign-in",
			"listRemovedAdhocLeases qits:agent": "only the leader's CLI hears of the workspaces they removed",
			"sweepBranches qits:desk":           "the desk may only rehearse the sweep, and the recorded one deletes",
			"sweepBranches qits:desk-admin":     "the desk may only rehearse the sweep, and the recorded one deletes",
			// The workers are the whole platform's (qits-5421).
			"createWorker qits:desk-admin":              "only the platform's delivery desk creates one, not the desk of another project",
			"endWorker qits:desk-admin":                 "only the platform's delivery desk ends one, not the desk of another project",
			"grantWorkerMemoryRequest qits:desk-admin":  "only the platform's delivery desk may grant worker memory, not the desk of another project",
			"refuseWorkerMemoryRequest qits:desk-admin": "only the platform's delivery desk may refuse worker memory, not the desk of another project",
			"releaseWorkerMemory qits:desk-admin":       "only the platform's delivery desk may release worker memory, not the desk of another project",
			// The placement nodes are the whole platform's (qits-5341).
			"sayNodeIsSameMachine qits:desk-admin": "only the platform's delivery desk may say so, not the desk of another project",
			"putPlacementNodes qits:desk-admin":    "only the platform's delivery desk may change them, not the desk of another project",
		},
	})
}

// ownPacts are this service's calls to other services, built from the
// providers' golden masters (their modules in go.mod): the libraries' kits
// (auth, eventstream with the lifecycle's durable listeners, the leases
// client) and the workspace tokens the lifecycle mints at qits-idp.
func ownPacts(t *testing.T) []contracts.ConsumerPact {
	// The durable listeners' message pacts (qits-5245) share one backend, built when a message is handed on.
	lb := &listenerBackend{t: t}
	return contracts.Merge(t,
		contracts.IdpPact(t, idpgoldenmasters.FS, contracts.IdpCalls{Discover: auth.PactDiscover, JWKS: auth.PactJWKS, Mint: auth.PactMint,
			// The gate (qits-3260): a caller's client pair, and a qits_tok_ value.
			Grant: auth.PactGrant, IntrospectToken: auth.PactIntrospectToken}),
		contracts.EventsPact(t, eventsgoldenmasters.FS, contracts.EventsCalls{
			Publish: eventstream.PactPublish, Body: eventstream.PactEventBody,
			Newest: eventstream.PactNewest, After: eventstream.PactAfter, PageSize: eventstream.PactPageSize,
			Listeners: []contracts.CatchUpListener{
				{ConsumerID: lifecycle.LeaseListenerID, Names: []string{targetevents.NameTargetLeaseChanged}},
				{ConsumerID: agents.DeskMentionsID, Names: []string{agents.NameEntityCommented}},
				// The review-thread notices (qits-3639).
				{ConsumerID: agents.ThreadNoticesID, Names: []string{agents.NameThreadCommented}},
				// The branch-delivery notices (qits-4036).
				{ConsumerID: agents.DeliveryNoticesID, Names: []string{agents.NameBranchDeliveryChanged}},
				// The standing project agent operational event listener (qits-4213).
				{ConsumerID: agents.StandingAgentsID, Names: []string{agents.NameEntityAssigned, agents.NameEntityTransitioned, agents.NameEntityCommented, agents.NameEntityBlockChanged}},
				{ConsumerID: waits.ListenerID, Names: []string{"*"}},
				// The names of repositories beside their UUIDs (qits-4935).
				{ConsumerID: readableids.ListenerID, Names: []string{readableids.EventRepositoryRenamed}},
				// The end of a deleted person's ad-hoc agents (qits-5568).
				{ConsumerID: agents.DeletedLeadersID, Names: []string{agents.NameUserDeleted}},
				// The certificate held in memory (qits-3258).
				{ConsumerID: certificate.ListenerID, Names: certificate.Events},
			},
		}),
		systemPact(t),
		// The workspace containers on nodes (qits-5341).
		nodesControlPact(t),
		credentialVolumesPact(t),
		tokensPact(t),
		lookbackPact(t),
		projectsPact(t),
		egressPact(t),
		releasePact(t),
		githostPact(t),
		// Its path names the slug: so qits-toggles knows that the toggle is used (qits-5400).
		contracts.TogglesPact(t, togglesgoldenmasters.FS, contracts.TogglesCalls{Bool: toggles.PactBool}, lifecycle.FillToggle, lifecycle.AgyTermsToggle),
		daemonPact(t),
		certificatesPact(t),
		// The certificate held in memory (qits-3258): tlscert's fetch, in the anchors' pact
		// file, since the same library makes both calls.
		contracts.CertificatesPact(t, certificatesgoldenmasters.FS, contracts.CertificatesCalls{Fetch: tlscert.PactFetch}),
		certificateEventsPact(t),
		systemListenersPact(t, lb),
		projectsListenersPact(t, lb),
		releaseListenersPact(t, lb),
		githostListenersPact(t, lb),
		idpListenersPact(t, lb),
	)
}

// egressPact covers the write-only credential hand-over and non-secret metadata
// calls to qits-egress-service (qits-5829).
func egressPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, egressgoldenmasters.FS, "qits-egress-service")
	withAuth := func(authHeader string) *http.Client {
		return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			req := r.Clone(r.Context())
			if authHeader != "" {
				req.Header.Set("Authorization", authHeader)
			}
			return http.DefaultTransport.RoundTrip(req)
		})}
	}
	return gm.Pact(t, "qits-workspaces-goservice", nil,
		contracts.GoldenRow{
			Trigger:        contracts.OnOperation("listLogins"),
			State:          "a claude credential is held",
			OperationID:    "getClaudeCredential",
			Client:         "internal/egress.Client.get",
			RequestHeaders: map[string]string{"Authorization": "{authorization}"},
			Consumes:       []string{"held", "usable", "expiresAt", "refreshExpiresAt", "source", "updatedAt", "lastRefreshAt", "lastRefreshError"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := &egress.Client{BaseURL: base, HTTP: withAuth(op.Params["authorization"])}
				st, err := c.ClaudeCredential(ctx)
				if err != nil {
					return err
				}
				if !st.Held {
					return fmt.Errorf("expected held claude credential, got %+v", st)
				}
				return nil
			},
		},
		contracts.GoldenRow{
			Trigger:        contracts.OnSchedule("QuotaPoller.poll"),
			State:          "a claude credential is held",
			OperationID:    "getClaudeQuota",
			Client:         "internal/egress.Client.get",
			RequestHeaders: map[string]string{"Authorization": "{authorization}"},
			Consumes:       []string{"limits[].window", "limits[].usedPercent", "limits[].resetsAt", "limits[].observedAt", "rateLimitedUntil", "refreshError"},
			AnyLength:      []string{"limits"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := &egress.Client{BaseURL: base, HTTP: withAuth(op.Params["authorization"])}
				st, err := c.ClaudeQuota(ctx, false)
				if err != nil {
					return err
				}
				if len(st.Limits) == 0 {
					return fmt.Errorf("expected claude quota limits, got %+v", st)
				}
				return nil
			},
		},
		contracts.GoldenRow{
			Trigger:        contracts.OnOperation("listLogins"),
			State:          "an agy credential is held",
			OperationID:    "getAgyCredential",
			Client:         "internal/egress.Client.get",
			RequestHeaders: map[string]string{"Authorization": "{authorization}"},
			Consumes:       []string{"held", "usable", "expiresAt", "idTokenEmail", "source", "updatedAt", "lastRefreshAt", "lastRefreshError"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := &egress.Client{BaseURL: base, HTTP: withAuth(op.Params["authorization"])}
				st, err := c.AgyCredential(ctx)
				if err != nil {
					return err
				}
				if !st.Held {
					return fmt.Errorf("expected held agy credential, got %+v", st)
				}
				return nil
			},
		},
		contracts.GoldenRow{
			Trigger:        contracts.OnOperation("startSignIn"),
			State:          "no claude credential is held",
			OperationID:    "putClaudeCredential",
			Client:         "internal/egress.Client.putReplace",
			RequestHeaders: map[string]string{"Authorization": "{authorization}"},
			Query:          map[string]string{"mode": "replace"},
			Body:           json.RawMessage(`{"accessToken":"contract-access-token","refreshToken":"contract-refresh-token","expiresAt":1893456000000}`),
			BodyType:       "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := &egress.Client{BaseURL: base, HTTP: withAuth(op.Params["authorization"])}
				return c.PutClaudeCredential(ctx, json.RawMessage(`{"accessToken":"contract-access-token","refreshToken":"contract-refresh-token","expiresAt":1893456000000}`))
			},
		},
		contracts.GoldenRow{
			Trigger:        contracts.OnOperation("startSignIn"),
			State:          "no agy credential is held",
			OperationID:    "putAgyCredential",
			Client:         "internal/egress.Client.putReplace",
			RequestHeaders: map[string]string{"Authorization": "{authorization}"},
			Query:          map[string]string{"mode": "replace"},
			Body:           json.RawMessage(`{"accessToken":"contract-access-token","refreshToken":"contract-refresh-token","expiresAt":1893456000000}`),
			BodyType:       "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := &egress.Client{BaseURL: base, HTTP: withAuth(op.Params["authorization"])}
				return c.PutAgyCredential(ctx, json.RawMessage(`{"accessToken":"contract-access-token","refreshToken":"contract-refresh-token","expiresAt":1893456000000}`))
			},
		},
	)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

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
	leasepact.RefreshLease, leasepact.PurgeWorkVolume, leasepact.ListTargets, leasepact.TargetCapacity,
}

// endReads is what Stop and Delete read of an ended lease: its id and state.
// Not the detail: qits-system writes the ?reason= into it, while the recorded
// answer was taken without one.
var endReads = []string{"id", "state"}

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
	p := leasepact.Pact(t, systemgoldenmasters.FS,
		leasepact.Row{Trigger: start, State: leasepact.QueuedWorkspaceLease, Call: leasepact.CreateLease},
		leasepact.Row{Trigger: start, State: leasepact.QueuedWorkspaceLease, Call: leasepact.GetLease},
		leasepact.Row{Trigger: reconcile, State: leasepact.QueuedWorkspaceLease, Call: leasepact.ListLeases},
		leasepact.Row{Trigger: reconcile, State: leasepact.RunningWorkspaceLease, Call: leasepact.ListLeases},
		leasepact.Row{Trigger: reconcile, State: leasepact.RunningWorkspaceLease, Call: leasepact.GetLease},
		leasepact.Row{Trigger: reconcile, State: leasepact.NoSuchLease, Call: leasepact.GetLease},
		leasepact.Row{Trigger: stop, State: leasepact.QueuedWorkspaceLease, Call: leasepact.EndLease, Reason: "stop-container by alice", Reads: endReads},
		leasepact.Row{Trigger: stop, State: leasepact.RunningWorkspaceLease, Call: leasepact.EndLease, Reason: "stop-container by alice", Reads: endReads},
		leasepact.Row{Trigger: stop, State: leasepact.NoSuchLease, Call: leasepact.EndLease, Reason: "stop-container by alice"},
		leasepact.Row{Trigger: remove, State: leasepact.RunningWorkspaceLease, Call: leasepact.EndLease, Reason: "delete-container by alice", Reads: endReads},
		leasepact.Row{Trigger: remove, State: leasepact.RunningWorkspaceLease, Call: leasepact.GetLease},
		leasepact.Row{Trigger: remove, State: leasepact.UnusedWorkspaceWorkVolume, Call: leasepact.PurgeWorkVolume},
		leasepact.Row{Trigger: remove, State: leasepact.NoSuchWorkVolume, Call: leasepact.PurgeWorkVolume},
		leasepact.Row{Trigger: sweep, State: leasepact.RunningWorkspaceLease, Call: leasepact.ListLeases},
		leasepact.Row{Trigger: sweep, State: leasepact.RunningWorkspaceLease, Call: leasepact.RefreshLease},
		leasepact.Row{Trigger: logins, State: leasepact.DeclaredTarget, Call: leasepact.ListTargets},
		// The lease targets' part of the desk's capacity (qits-5341).
		leasepact.Row{Trigger: contracts.OnOperation("getWorkspaceCapacity"), State: leasepact.ConnectedTargetWithLeases, Call: leasepact.TargetCapacity},
	)
	p.Provider = "qits-system-goservice"
	return p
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
			// Delete is Revoke that logs its failure; both variants are no failure (404 included).
			Client: "internal/lifecycle.TokenClient.Revoke", RequestHeaders: basic,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := client(op)
				if err != nil {
					return err
				}
				c.IdpURL = base + "/idp"
				return c.Revoke(ctx, op.Params["tokenId"])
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
				tok, err := c.Commission(ctx, row, op.Params["projectId"], "")
				if err == nil && (tok.ID == "" || tok.Value == "") {
					err = errors.New("the commissioned token names no id or value")
				}
				return err
			},
		},
		// The recording states no workspace claim (qits-5124), so the row says its own body.
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("ensureWorkspaceContainer"), State: "a workspace's token being commissioned to push nothing",
			OperationID: "commissionToken", Variant: "(its workspace named)", Client: "internal/lifecycle.TokenClient.commissionOnce",
			RequestHeaders: basic, Consumes: []string{"tokenId", "token", "subject"},
			Body: mustJSON(t, map[string]any{"contextKind": "workspace", "contextId": "7",
				"claims": map[string]any{"project": projectID, "workspace": "qits/qits-qits/ws-7"}, "gitRefs": []string{}}), BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := client(op)
				if err != nil {
					return err
				}
				c.IdpURL = base + "/idp"
				_, err = c.Commission(ctx, 7, projectID, "qits/qits-qits/ws-7")
				return err
			},
		},
		// A node's login to pull an image with (qits-5487). The recording is of another kind, so the row says its own body.
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("ensureWorkspaceContainer"), State: "a release step's token being commissioned to expire",
			OperationID: "commissionToken", Variant: "(a registry login)", Client: "internal/lifecycle.TokenClient.commissionOnce",
			RequestHeaders: basic, Consumes: []string{"tokenId", "token", "subject"},
			Body: mustJSON(t, map[string]any{"contextKind": "image-pull", "contextId": "ws-7 preparation", "gitRefs": []string{}, "expiresIn": 1800}), BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := client(op)
				if err != nil {
					return err
				}
				c.IdpURL = base + "/idp"
				_, err = c.CommissionImagePull(ctx, "ws-7 preparation")
				return err
			},
		},
		agentMinted(t, "(its branch)", "an agent's token being commissioned", "refs/heads/ticket/contract", "refs/heads/ticket/contract-*"),
		agentMinted(t, "(no branch)", "an agent's token being commissioned to push nothing"),
		// An admin agent's (qits-5065). The recording is of another kind, so the row says its own body.
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("createAdhocAgent"), State: "an agent's token being commissioned to push nothing",
			OperationID: "commissionToken", Variant: "(an admin agent's)", Client: "internal/lifecycle.TokenClient.commissionOnce",
			RequestHeaders: basic, Consumes: []string{"tokenId", "token", "subject"},
			Body: mustJSON(t, map[string]any{"contextKind": "workspace-admin", "contextId": "agent-" + agentActive,
				"claims": map[string]any{"agent": agentActive, "agent_id": agentActive, "project": projectID}, "gitRefs": []string{}}), BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := client(op)
				if err != nil {
					return err
				}
				c.IdpURL = base + "/idp"
				_, err = c.CommissionAgent(ctx, agentActive, projectID, nil, true, "")
				return err
			},
		},
		// An ad-hoc agent's, which names its leader (qits-5568), and the refusal of one whose leader was deleted.
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("createAdhocAgent"), State: "an agent's token being commissioned for its person",
			OperationID: "commissionToken", Client: "internal/lifecycle.TokenClient.commissionOnce",
			RequestHeaders: basic, Consumes: []string{"tokenId", "token", "subject"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := client(op)
				if err != nil {
					return err
				}
				c.IdpURL = base + "/idp"
				tok, err := c.CommissionAgent(ctx, op.Params["agentId"], op.Params["projectId"], nil, true, op.Params["userId"])
				if err == nil && (tok.ID == "" || tok.Value == "" || tok.Subject == "") {
					err = errors.New("the agent's token names no id, value or subject")
				}
				return err
			},
		},
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("createAdhocAgent"), State: "an agent's token being commissioned for a person who was deleted",
			OperationID: "commissionToken", Client: "internal/lifecycle.TokenClient.commissionOnce",
			RequestHeaders: basic, Consumes: []string{"error_description"}, Exact: []string{"error_description"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := client(op)
				if err != nil {
					return err
				}
				c.IdpURL = base + "/idp"
				if _, err = c.CommissionAgent(ctx, op.Params["agentId"], op.Params["projectId"], nil, true, op.Params["userId"]); !errors.Is(err, lifecycle.ErrPersonGone) {
					return fmt.Errorf("the refusal for a deleted person reads as %v", err)
				}
				return nil
			},
		},
		// Tokens that name no project (qits-5404).
		withoutProject(t, "ensureWorkspaceContainer", "(a container's, no project)", "workspace", "7", map[string]any{"workspace": "qits/qits-qits/ws-7"},
			func(ctx context.Context, c *lifecycle.TokenClient) error {
				_, err := c.Commission(ctx, 7, "", "qits/qits-qits/ws-7")
				return err
			}),
		withoutProject(t, "renewAgentToken", "(an agent's, no project)", "workspace", "agent-"+agentActive, map[string]any{"agent": agentActive, "agent_id": agentActive},
			func(ctx context.Context, c *lifecycle.TokenClient) error {
				_, err := c.CommissionAgent(ctx, agentActive, "", nil, false, "")
				return err
			}),
		withoutProject(t, "createAdhocAgent", "(an admin agent's, no project)", "workspace-admin", "agent-"+agentActive, map[string]any{"agent": agentActive, "agent_id": agentActive},
			func(ctx context.Context, c *lifecycle.TokenClient) error {
				_, err := c.CommissionAgent(ctx, agentActive, "", nil, true, "")
				return err
			}),
		withoutProject(t, "renewAgentToken", "(a standing agent's, no project)", "project-agent", "qits-developer", map[string]any{"agent_id": agentActive},
			func(ctx context.Context, c *lifecycle.TokenClient) error {
				_, err := c.CommissionStandingAgent(ctx, agentActive, "qits", "", "developer", nil)
				return err
			}),
		withoutProject(t, "renewAgentToken", "(the desk's, no project)", "desk-delivery", projectID, map[string]any{"agent_id": agentActive},
			func(ctx context.Context, c *lifecycle.TokenClient) error {
				_, err := c.CommissionProjectAgent(ctx, agentActive, "desk-delivery", projectID, "", "")
				return err
			}),
		withoutProject(t, "renewAgentToken", "(a desk session's, no project)", "desk-session", projectID, map[string]any{"agent_id": agentActive},
			func(ctx context.Context, c *lifecycle.TokenClient) error {
				_, err := c.CommissionProjectAgent(ctx, agentActive, "desk-session", projectID, "", "")
				return err
			}),
		withoutProject(t, "renewAgentToken", "(a named agent's, no project)", "named-agent", projectID, map[string]any{"agent_id": agentActive},
			func(ctx context.Context, c *lifecycle.TokenClient) error {
				_, err := c.CommissionProjectAgent(ctx, agentActive, "named-agent", projectID, "", "")
				return err
			}),
		withoutProject(t, "renewAgentToken", "(a refinement's, no project)", "refinement", "8", map[string]any{"agent_id": agentActive, "entity": "qits-9"},
			func(ctx context.Context, c *lifecycle.TokenClient) error {
				_, err := c.CommissionProjectAgent(ctx, agentActive, "refinement", "8", "", "qits-9")
				return err
			}),
		withoutProject(t, "createWorker", "(a worker's)", "workspace", "agent-"+agentActive, map[string]any{"agent": agentActive, "agent_id": agentActive},
			func(ctx context.Context, c *lifecycle.TokenClient) error {
				_, err := c.CommissionAgent(ctx, agentActive, "", nil, false, "")
				return err
			}),
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("renewAgentToken"), State: "an agent's token whose stated Git refs are refused",
			OperationID: "commissionToken", Variant: "(refs refused)", Client: "internal/lifecycle.TokenClient.commissionOnce",
			RequestHeaders: basic, Body: agentCommission(t, "refs/tags/contract"), BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := client(op)
				if err != nil {
					return err
				}
				c.IdpURL = base + "/idp"
				_, err = c.CommissionAgentWith(ctx, op.Params["agentId"], op.Params["projectId"], []string{op.Params["refusedGitRef"]}, false, "")
				if err == nil || !strings.Contains(err.Error(), "answered 400") {
					return fmt.Errorf("a refused Git ref is not answered 400: %v", err)
				}
				return nil
			},
		},
		contracts.GoldenRow{
			Trigger: contracts.OnSchedule("StandingAgentReconciler.syncGitRefs"), State: "a commissioned token",
			OperationID: "replaceTokenGitRefs", Client: "internal/lifecycle.TokenClient.SyncTokenGitRefs",
			RequestHeaders: basic, Body: mustJSON(t, map[string]any{"gitRefs": []string{"refs/heads/contract/run-1"}}), BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := client(op)
				if err != nil {
					return err
				}
				c.IdpURL = base + "/idp"
				return c.SyncTokenGitRefs(ctx, op.Params["tokenId"], []string{"refs/heads/contract/run-1"})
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

// agentMinted is the token of an agent of one item, as its renewal mints it (qits-3344): its branch's
// refs, or none.
func agentMinted(t *testing.T, variant, state string, refs ...string) contracts.GoldenRow {
	return contracts.GoldenRow{
		Trigger: contracts.OnOperation("renewAgentToken"), State: state, OperationID: "commissionToken", Variant: variant,
		Client: "internal/lifecycle.TokenClient.commissionOnce", RequestHeaders: map[string]string{"Authorization": "{authorization}"},
		Body: agentCommission(t, refs...), BodyType: "application/json",
		Consumes: []string{"tokenId", "token", "subject"},
		Call: func(ctx context.Context, base string, op contracts.Operation) error {
			id, secret, err := basicCredential(op.Params["authorization"])
			if err != nil {
				return err
			}
			c := &lifecycle.TokenClient{IdpURL: base + "/idp", ClientID: id, ClientSecret: secret, HTTP: http.DefaultClient}
			tok, err := c.CommissionAgent(ctx, op.Params["agentId"], op.Params["projectId"], refs, false, "")
			if err == nil && (tok.ID == "" || tok.Value == "" || tok.Subject == "") {
				err = errors.New("the agent's token names no id, value or subject")
			}
			return err
		},
	}
}

// withoutProject is the mint of a token that names no project. No recording is of one, so the row says its own body.
func withoutProject(t *testing.T, operation, variant, kind, contextID string, claims map[string]any, mint func(context.Context, *lifecycle.TokenClient) error) contracts.GoldenRow {
	return contracts.GoldenRow{
		Trigger: contracts.OnOperation(operation), State: "an agent's token being commissioned to push nothing", OperationID: "commissionToken", Variant: variant,
		Client: "internal/lifecycle.TokenClient.commissionOnce", RequestHeaders: map[string]string{"Authorization": "{authorization}"},
		Body:     mustJSON(t, map[string]any{"contextKind": kind, "contextId": contextID, "claims": claims, "gitRefs": []string{}}),
		BodyType: "application/json", Consumes: []string{"tokenId", "token", "subject"},
		Call: func(ctx context.Context, base string, op contracts.Operation) error {
			id, secret, err := basicCredential(op.Params["authorization"])
			if err != nil {
				return err
			}
			return mint(ctx, &lifecycle.TokenClient{IdpURL: base + "/idp", ClientID: id, ClientSecret: secret, HTTP: http.DefaultClient})
		},
	}
}

// agentCommission is the body that commissions the token of the recordings'
// agent with these refs. The recordings state no agent_id (qits-5274), so the
// rows say their own body.
func agentCommission(t *testing.T, refs ...string) []byte {
	const agent, project = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"
	return mustJSON(t, map[string]any{"contextKind": "workspace", "contextId": "agent-" + agent,
		"claims": map[string]any{"agent": agent, "agent_id": agent, "project": project}, "gitRefs": append([]string{}, refs...)})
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
	systemLib := leasepact.Library(leaseCalls...)
	systemLib.Provider = "qits-system-goservice"
	contracts.Libraries = append(contracts.Libraries, systemLib)
	// qits-integrations-golib names no operation for trust.NewAnchors yet; certificatesPact holds getAnchors.
	for i := range contracts.Libraries {
		if contracts.Libraries[i].Name == "trust.NewAnchors" && len(contracts.Libraries[i].Operations) == 0 {
			contracts.Libraries[i].Operations = []string{"getAnchors"}
		}
	}
	contracts.Guard(t, contracts.GuardOptions{
		Pacts: ownPacts(t),
		Excluded: map[string]string{
			contracts.ExcludedListenerPrefix + waits.ListenerID: "it takes every event to close waits on any name an agent declares, so its message pacts cannot be enumerated",
		},
	})
}
