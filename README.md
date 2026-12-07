# qits-workspaces-goservice

qits-workspaces, rewritten in Go (epic qits-3328): the Java service's (`qits-workspaces-service`)
API, with every workspace container started by a runner through a qits-system lease. It has no
Docker socket, no qits-containers client and no admin workspaces (owner rulings 2026-12-07).

**This is the skeleton (qits-3339).** The service starts, migrates its databases, checks every
caller's roles as the Java service does, and answers each route with 501 until the task that
implements the route lands. The schema and its queries are in place (qits-3340); see "Database".

It serves `workspaces-go.qits.<domain>` while the Java service keeps `workspaces.qits.<domain>`
(qits-3352 moves the name at the cutover).

## Routes

Every route of the Java service, under the same path. `internal/api` holds them as one table per
Java controller, each route with the roles of its `@RolesAllowed` and the task that implements it.

| Routes | Count | Task |
|---|---|---|
| `/workspaces/api/workspaces…` (lifecycle, reads) | 8 | qits-3341 |
| `/workspaces/daemon/{id}`, `/workspaces/daemon/stream/…`, `/workspaces/container/…`, `/workspaces/agent/…` | 4 | qits-3342 (done; see "Workspace daemons") |
| `/workspaces/api/agents…`, `/workspaces/api/agent-dispatches…`, `…/workspaces/{id}/agents` | 16 | qits-3344 |
| sessions, transcripts, prompt drafts and attachments | 12 | qits-3345 |
| `/workspaces/api/agents/{agentId}/waits…`, `/desks/{projectId}/waits…`, `/project-agent/waits…` | 9 | qits-3346 |
| branches, gc, history, work, pins, capture, the three event streams | 14 | qits-3347 |
| `GET /workspaces/q/health/ready`, `…/live`, `…/started`, `GET /workspaces/q/openapi` | | |

A route checks the caller first: no or an invalid bearer is 401, a token without one of the route's
roles 403, and the idp out of reach 503. Then it answers 501 with the Java service's error body,
`{"message": "Not implemented yet: qits-3344 brings this route.", "code": "NOT_IMPLEMENTED"}`.

## Who may do what

- **A caller proves itself with an idp bearer** (`Authorization: Bearer`), checked by
  qits-integrations-golib `auth`.
- **Each route admits the roles its Java controller names**: the method's `@RolesAllowed`, else the
  class's. The raw routes admit what their Java classes check by hand: the control socket
  `qits:system` and `qits:agent`; the container proxy `qits:admin`, `qits:admin-agent` and
  `qits:agent`; the agent proxy those and `qits:desk`, `qits:desk-admin`.
- **`qits:system` may use every API** (owner ruling, qits-3092).
- **The daemon's stream tunnel** (`/workspaces/daemon/stream/<nonce>`) checks no bearer: the nonce
  is its authentication, as in Java.
- What a role alone cannot say comes with each route's task. For the daemon routes, see
  "Workspace daemons".

## Configuration

| Variable | Meaning |
|---|---|
| `QITS_RESOURCE_DB_*` | Required. The service's own database. |
| `QITS_RESOURCE_EVENTSTREAM_*` | Required. The eventstream outbox's database. |
| `QITS_RESOURCE_IDP_URL`, `_CLIENT_ID`, `_CLIENT_SECRET` | Required (the URL, or `QITS_DOMAIN`). The service's idp client. |
| `QITS_HTTP_ADDR` | Where it listens. Default `:8080`. |
| `QITS_WORKSPACE_DAEMON_API_TOKEN` | The bearer the service sends to a workspace daemon's API. Default `qits-workspace-daemon`, the daemon's own default. |
| `QITS_WORKSPACES_DB_RETRY_DEADLINE` | How long a database call waits out a database that is not there yet. Default `15s`; `15S` and `PT15S` work too. |

A missing required setting stops the start, with an error that names it. There is no flag that
lets the service start without them.

Events name the publisher `qits-workspaces-goservice`, fixed.

## Workspace daemons

Each workspace container runs qits-workspace-daemon (Java, unchanged). It dials the control socket;
the service reaches the daemon's API through a reverse tunnel.

- **`internal/daemonproto`**: the daemon protocol's frames and codec, byte for byte the Java
  `qits-workspace-daemon-protocol` jar. `testdata/` holds frames the jar wrote (`Gen.java` made
  them); the tests decode and re-encode every one.
- **`internal/daemonhost`**: the control socket (`/workspaces/daemon/{id}`), the registry of
  connected daemons, the tunnel (`/workspaces/daemon/stream/<nonce>`) and `Client`, the typed
  calls into a daemon's API. Other packages use `Registry.Live`, `Registry.Listen` (connect, each
  frame, disconnect) and `Client.Do`. `daemontest` is a fake daemon for tests.
- **`internal/daemonproxy`**: `/workspaces/container/<id>/…` and `/workspaces/agent/<uuid>/…`,
  HTTP and WebSocket, forwarded through the tunnel with the service's bearer.

Who reaches what, beyond the roles:

- **Control socket**: `qits:system` any workspace; a `qits:agent` caller only the workspace whose
  token has its subject, else 403.
- **Tunnel**: the nonce is single use and lives 10 s. A workspace that holds a token needs that
  token's bearer on the dial-back; anything else is 404.
- **Container proxy**: `qits:system`, `qits:admin` and `qits:admin-agent` any workspace; an agent
  the workspace bound to its subject, or the one its live agent runs in.
- **Agent proxy**: an agent only itself; the desk (`qits:desk`, `qits:desk-admin`) only GET, and no
  WebSocket.

## Database

The Java service's schema as it stands after its V44, as one fresh schema
(`migrations/V0002__workspaces.sql`): `workspace`, `workspace_event`, `agent_worktree`,
`agent_branch`, `agent_wait`, `agent_prompt_draft`, `agent_prompt_attachment` and
`transcript_usage_message`. Nothing of the Java database is imported (owner ruling 2026-12-04).

- **Left out**: `legacy_placement`, and the workspace columns only dropped features wrote (admin,
  DIRECT placement, editor, the branch and work item of a workspace from before qits-1152). The
  migration's header names each one and why. The API answers them as constants: `admin: false`,
  `placement: "TARGET"`, null for the rest (`store.Placement`).
- **Queries** are SQL in `internal/store/queries`, one file per Java repository, compiled by sqlc
  (`sqlc.yaml`) into `internal/store`. Run `sqlc generate` after changing a query or a migration,
  and commit the result; CI runs `sqlc diff` and `sqlc vet`.
- **A row changes as a Hibernate flush changed it**: read it locked (`LockWorkspace`, `LockAgent`,
  `LockWait`), change the struct, write it back whole (`UpdateWorkspace`, `UpdateAgent`,
  `UpdateWait`), in one transaction (`Queries.WithTx`). The compare-and-set writes of the Java
  repositories (`RecordLease`, `StopLeaseless`, `MarkWaitAnnounced`) are queries of their own.
- **Entity docs**: `docs/database/workspaces.md` and `docs/entities.json`, written by
  `TestEntityDiagram` and `TestEntityExposure` (`internal/contracts`). Rewrite them with
  `QITS_GOLDEN_UPDATE=true go test ./internal/contracts/ -run TestEntity`. The release publishes
  them once qits-3348 declares them.

## Building and tests

    go vet ./... && go test ./...

- No test skips (owner ruling): a test runs or fails. The tests that need Postgres start an
  embedded one per package with qits-integrations-golib's `pgtest`. They need `QITS_DOMAIN` and
  go's credential for qits-mirror (`GOAUTH`, unset means netrc); see `pgtest` in
  qits-integrations-golib's README.
- `internal/api` tests every route: no bearer 401, a wrong role 403, each named role and
  `qits:system` 501, or the handler for a route that has one.
- The schema is `migrations/V<NNNN>__<name>.sql`, applied at start. Never edit an applied
  migration.
- The contract tests link libpact_ffi (CGO); see qits-integrations-golib's README.
- `internal/gitmirror` (the git mirror, qits-3343) tests against real local bares and a local
  `git http-backend`; it needs `git` 2.38 or newer with `git-http-backend`.

## Contracts

Declared in `.config/qits/release.yml` and checked by qits-integrations-golib's `contracts` package
from `internal/contracts`. While every route answers 501 only this is declared:

- **This service's own pacts.** Every outbound call is a library's: the idp calls of `auth` and the
  publish of `eventstream`. `TestOwnPacts` writes `pacts/`; `TestEveryCallHasAPact` fails on a
  call no pact covers. `daemonhost.Client.Do` is excluded until its first caller (qits-3344,
  qits-3345) adds the pact with qits-workspace-daemon.
- **The OpenAPI document**, `docs/planned/openapi.yml`: the Java document, with the four routes Java
  hides from it (`captureWork` and the three event streams). Served at `/workspaces/q/openapi`.
  `TestOpenAPI` holds it to the routes. It is not `docs/openapi.yml` yet, because qits-ci's
  golden-master coverage gate (qits-1940) refuses a release whose `docs/openapi.yml` has an
  operation with no golden master.

qits-3348 adds the rest: the consumers' pacts (`provider: qits-workspaces-service`), the Java
golden masters, `docs/openapi.yml` and its `@apidocs` artifact.

Rewrite the pacts with `QITS_GOLDEN_UPDATE=true go test ./internal/contracts/`, and review the diff.
