# qits-workspaces-goservice

qits-workspaces, rewritten in Go (epic qits-3328): the Java service's (`qits-workspaces-service`)
API, with every workspace container started by a runner through a qits-system lease, or placed on a
node through nodes-control (qits-5341, "Placement through nodes-control"). It has no
Docker socket, no qits-containers client and no admin workspaces (owner rulings 2026-12-07); a
person's admin agent (qits-5065) has a role and no Docker, see "Ad-hoc agents".

It serves `workspaces.qits.<domain>` and answers every route itself (qits-3352).

## Routes

Every route of the Java service, under the same path, and a few of its own. `internal/api` holds the
operations of `docs/openapi.yml` with the roles of their `@RolesAllowed`, by Java controller; the
daemon's sockets and the proxies are in `internal/server`.

| Routes | Count | Task |
|---|---|---|
| `/workspaces/api/workspaces…` (lifecycle, reads) | 8 | qits-3341 |
| `/workspaces/daemon/{id}`, `/workspaces/daemon/stream/…`, `/workspaces/container/…`, `/workspaces/agent/…` | 4 | qits-3342 (done; see "Workspace daemons") |
| `/workspaces/api/agents…`, `/workspaces/api/agent-dispatches…`, `…/workspaces/{id}/agents` | 14 | qits-3344 |
| sessions, transcripts, prompt drafts and attachments | 12 | qits-3345 (done; see "Prompts and transcripts") |
| `/workspaces/api/agents/{agentId}/waits…`, `/desks/{projectId}/waits…`, `/project-agent/waits…` | 9 | qits-3346 |
| `GET /workspaces/api/live` | 1 | qits-5603 (see "Branches, reads and event streams") |
| `/workspaces/api/waits…` | 3 | qits-4517 (Java has none) |
| branches, gc, history, work, pins, capture, the three event streams | 14 | qits-3347 (done; see "Branches, reads and event streams") |
| `GET /workspaces/q/health/ready`, `…/live`, `…/started`, `GET /workspaces/q/openapi` | | |

`GET /workspaces/api/workspaces` without `repositoryId` lists the ACTIVE workspaces of every repository,
`?project=<slug or name>` those of one project (qits-5418). It is one read of the rows, which carry the names of
their repository and project; the git host is not asked, so `repositoryMainBranch` is null there. Whoever
may read the list of one repository may read it: that list never looked at the caller's project.

A route checks the caller first: no or an invalid bearer is 401, a token without one of the route's
roles 403, and the idp out of reach 503. An operation then answers.

## The generated API (qits-4859)

`openapigen` makes `internal/apigen`, the types and the routes, from `docs/openapi.yml`. Run it after a
change there and commit what it writes: `go run qits.wohlben.eu/qits-integrations-golib/openapigen generate`.
The release's gate runs its `check`. A status, a field or an enum value the document lacks does not
compile. A refusal of a status the operation does not name there is a 500, so a new one goes into the
document first (`internal/calls`). The routes that are no operation stand in `openapigen.yaml`. A body
or a parameter the document marks `x-qits-raw` is checked by its operation, in the operation's own words.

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

## Direct ingress (qits-3260)

With `tls: wildcard` in `.config/qits/deployments.yml` the deployer hands the service the platform
certificate (`QITS_TLS_CERT_FILE`, `QITS_TLS_KEY_FILE`) and its names (`QITS_SERVED_HOSTS`). With
both files set, the service serves its own host, with no edge in front of it (qits-integrations-golib
`tlsserve`, `auth.Normalizer`, `cors`; `internal/ingress`):

- **TLS on 443**, HTTP/2 offered. A TLS request for a name not in `QITS_SERVED_HOSTS` gets 421.
  Port 8080 stays and serves everything. Callers reach 443 directly (`ingress: direct`, the only
  mode), and qits-dns points the name at the service.
- **The certificate in memory** (qits-3258, `certificate_reload: memory`, `internal/certificate`):
  the service starts from the deployer's files, so it starts while qits-certificates is away. Then
  qits-integrations-golib `tlscert` fetches each new certificate from qits-certificates with the
  service's bearer (on `CertificateIssued` and `CertificateExpiring`, and 7 days before the held
  one ends) and serves it on the next handshake, with no redeploy. A new certificate that covers no
  served name the held one lacks is ignored. Readiness check `public-certificate`.
- **The gate**, on 443 and on 8080. Every credential form arrives at the routes as
  `Authorization: Bearer <JWT>`: Bearer JWT is checked offline; Bearer or Basic `qits_tok_` (a
  workspace daemon's or an agent's `QITS_TOKEN`) is introspected at idp with the service's own
  client; a Basic client id and secret is spent at idp. A browser WebSocket's bearer subprotocol is
  taken from a page under the domain or a loopback page. A refusal is 401 with a Bearer and a Basic
  challenge; idp out of reach is 503 with `Retry-After`. `X-Qits-*` headers pass only with a
  `qits:system` JWT. The rules under "Who may do what" still apply behind the gate.
- **Open without a credential**, as today: `/workspaces/q/health`, `/live`, `/ready`, `/started`
  and `/workspaces/q/openapi` (exact paths), and the daemon's stream tunnel under
  `/workspaces/daemon/stream/` (clean paths only; the nonce is its authentication). A credential
  that is presented is always checked.
- **CORS** with the rules the retired edge used: https pages under `QITS_DOMAIN` with credentials, loopback pages
  without; a preflight is answered before the gate. It replaces the capture path's own `*`, as the
  edge did.

Without the certificate nothing of this is on, and the service behaves as before. One certificate
file without the other stops the start. Settings turn parts off without a release:
`QITS_INGRESS_TLS_ENABLED=false` (all of it), `QITS_INGRESS_AUTH_ENABLED=false` (the gate),
`QITS_INGRESS_CORS_ENABLED=false`. `ingress_test.go` runs the whole service from its environment
and takes each caller's credential form through the gate on both ports.

## Configuration

| Variable | Meaning |
|---|---|
| `QITS_RESOURCE_DB_*` | Required. The service's own database. |
| `QITS_RESOURCE_EVENTSTREAM_*` | Required. The eventstream outbox's database. |
| `QITS_RESOURCE_IDP_URL`, `_CLIENT_ID`, `_CLIENT_SECRET` | Required (the URL, or `QITS_DOMAIN`). The service's idp client. |
| `QITS_HTTP_ADDR`, `QITS_HTTPS_ADDR` | The plain and the TLS listen address. Default `:8080` and `:443`. |
| `QITS_TLS_CERT_FILE`, `QITS_TLS_KEY_FILE`, `QITS_SERVED_HOSTS` | Set by the deployer for `tls: wildcard`: see "Direct ingress". |
| `QITS_INGRESS_TLS_ENABLED`, `QITS_INGRESS_AUTH_ENABLED`, `QITS_INGRESS_CORS_ENABLED` | Turn parts of direct ingress off. Default `true`. |
| `QITS_WORKSPACE_DAEMON_API_TOKEN` | The bearer the service sends to a workspace daemon's API. Default `qits-workspace-daemon`, the daemon's own default. |
| `QITS_WORKSPACES_DB_RETRY_DEADLINE` | How long a database call waits out a database that is not there yet. Default `15s`; `15S` and `PT15S` work too. |
| `QITS_DOMAIN` | The public domain. A workspace container dials home to `wss://<daemon host>.qits.<domain>`; with no public domain every start fails `EDGE_PLANE_UNCONFIGURED`. |
| `QITS_SYSTEM_URL`, `QITS_PROJECTS_URL` | qits-system's and qits-projects' origins. Default `https://system.qits.<domain>`, `https://projects.qits.<domain>`; with neither the setting nor `QITS_DOMAIN` the start stops. |
| `QITS_WORKSPACES_DAEMON_HOST` | The host a workspace daemon dials home to, under `qits.<domain>`. Default `workspaces`. |
| `QITS_WORKSPACES_IMAGE_VERSION_OVERRIDE`, `_TIMEZONE`, `_AUTO_PUSH_ENABLED` | The workspace container: image tag (default the `WORKSPACE_IMAGE` pin in `docker/Dockerfile`, bumped by qits-maintenance; the override is for emergencies only and is logged), `TZ` (`UTC`), auto push (`true`). It gets `QITS_WORKSPACE_DAEMON_API_TOKEN` too. |
| `QITS_WORKSPACES_TELEMETRY_ENABLED` | `true` gives a new container `QITS_WORKSPACE_DAEMON_TELEMETRY=true`: its daemon sends its own logs and spans to qits-observability. Default `true`; `false` turns it off. A workspace on a person's own machine never gets it. See "Workspace lifecycle". |
| `QITS_GO_MODULE_PREFIX` | What the platform's own Go modules start with, as the sources' `go.mod` files carry it. Set it (the same in qits-artifacts-goservice and qits-release-service) on a platform whose domain is not the sources': a new workspace is told it by the same name, and its `GONOSUMDB` names it. Default: not set, and nothing is told, as with `qits.<QITS_DOMAIN>`. It must be `qits.` and a domain name; any other value, a blank one too, stops the start. |
| `QITS_WORKSPACES_MEMORY_LIMIT`, `_MEMORY_SWAP_LIMIT`, `_CPUS`, `_PIDS_LIMIT`, `_OOM_SCORE_ADJ` | The container's limits. Default `6g`, `8g`, unset, unset, `600`. |
| `QITS_GITHOST_URL` | The git host's origin, for branch merge, cleanup and the sweep. Default `https://githost.qits.<domain>`; with neither the setting nor `QITS_DOMAIN` the start stops. |
| `QITS_GIT_AUTHOR_NAME`, `QITS_GIT_AUTHOR_EMAIL` | Who merge commits are by. Default `qits`, `qits@local`. |
| `QITS_WORKSPACES_GIT_NETWORK_TIMEOUT`, `_GIT_MIRROR_FRESHNESS` | One call to the git host, and how long a fetched mirror counts as fresh. Default `120s`, `5s`. |
| `QITS_WORKSPACES_LEASE_RECONCILE_INTERVAL`, `_LEASELESS_GRACE`, `_RESOLVER_REFRESH_INTERVAL`, `_REFRESH_SETTLE`, `_REFRESH_COOLDOWN`, `_LOGIN_RECONCILE_INTERVAL`, `_COMMISSION_RECONCILE_INTERVAL`, `_COMMISSION_PATIENCE`, `_AGENT_CONFIGURATION_PATIENCE`, `_PROVISION_CONNECT_TIMEOUT`, `_ADHOC_CONNECT_TIMEOUT`, `_PROVISION_TIMEOUT` | The sweeps and waits, with the Java defaults: `30s`, `5m`, `5m`, `60s`, `30m`, `5m`, `1h`, `30s`, `15s` (new, see "Workspace lifecycle"), `30s`, `5m` (new, ad-hoc workspaces only), `15m`. |

| `QITS_WORKSPACES_NODES_URL` | nodes-control's origin (qits-5341). Default `https://nodes.<domain>`, the landing host of the project nodes; with neither, there is no nodes-control and every workspace gets a lease. Which nodes a workspace goes to is no setting: see "Placement through nodes-control". |
| `QITS_WORKSPACES_CONTAINER_MEMORY_MB` | The memory of a workspace container on a node, swap included, in MiB. Default `6144`. |
| `QITS_WORKSPACES_PROJECT_CONTAINER_MEMORY_MB` | The same for a project workspace, the one with the desk, the UI builder and the refinement rooms (qits-5402). Default `3072`. |
| `QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_MB` | The same for a worker's workspace (qits-5421). Default `10240`. |
| `QITS_WORKSPACES_NODE_VOLUMES` | The shared volumes of an operator who renamed the runner's (`QITS_SYSTEM_RUNNER_*_VOLUME`), by node id or name (only the id outlives a rename), as JSON: `{"ws-proof":{"credential":"…","m2":"…","pnpm":"…"}}`, each left out keeping its default. The last word over the credential volume qits-system reports. Default: none. |
| `QITS_WORKSPACES_CONTAINER_RECONCILE_INTERVAL`, `_PREPARE_TIMEOUT` | The container watch, and how long the preparation container before a start may take. Default `10s`, `2m`. |
| `QITS_WORKSPACES_FILL_MEMORY_MB`, `_FILL_TIMEOUT`, `_DIRECTORY_SWEEP_INTERVAL` | The filling container's memory and time, and how often ended directories are cleaned up. Default `1024`, `8m`, `10m`. The filling waits up to 4 minutes for others on its node, so the time has to be well above that. It begins once the node has the image. 10 minutes or more are refused at the start: the container watch gives a container up that no row names 20 minutes after its request, and the pull may take 9 of them. |
| `QITS_WORKSPACES_LATE_DAEMON_GRACE` | How long after a missed `_PROVISION_CONNECT_TIMEOUT` nothing automatic starts the workspace again or moves its agents, since its daemon may still connect (qits-5438). Default `5m`; `0` turns the holding back off. |
| `QITS_WORKSPACES_WORKERS_ENABLED` | `false` lets no worker be created (qits-5421), see "Workers". Default `true`. |
| `QITS_WORKSPACES_ADHOC_REPORT_GRACE` | How long a claimed ad-hoc lease lives without a report of its CLI. Default `10m`. |
| `QITS_WORKSPACES_DATA_DIR` | The service's own tree, on its volume: the transcripts and the git mirrors (`mirrors/`, `worktrees/`, a cache refilled from the git host). Default `/data/workspaces`. |
| `QITS_WORKSPACES_TRANSCRIPT_STORE_ROOT` | Where the daemons' transcripts are kept. Default `<data dir>/transcripts`. |
| `QITS_WORKSPACES_PROMPT_DRAFT_MAX_BYTES`, `_PROMPT_ATTACHMENT_MAX_BYTES` | A draft's content and prompt together, and one image, in bytes. Default `2097152` each; at most 64 MiB. |
| `QITS_TRUST_ANCHORS_URL` | Where the platform CA bundle is polled, for a new lease's `QITS_TRUST_ANCHORS` (as Java). Default `https://certificates.qits.<domain>/certificates/api/anchors`; with neither the setting nor `QITS_DOMAIN`, leases go without it. |

A missing required setting stops the start, with an error that names it. There is no flag that
lets the service start without them.

Events name the publisher `qits-workspaces-goservice`, fixed.

## Workspace daemons

Each workspace container runs qits-workspace-daemon (Java, unchanged). It dials the control socket;
the service reaches the daemon's API through a reverse tunnel.

- **`internal/daemonproto`**: the daemon protocol's frames and codec, byte for byte the Java
  `qits-workspace-daemon-protocol` jar. `testdata/` holds frames the jar wrote (`Gen.java` made
  them); the tests decode and re-encode every one. `agentPushRefused` (qits-5113) is newer than the
  jar, and so is the optional `projectSlug` of it and of `agentBranchPushed` (qits-5430): the project of
  the pushed repository, since two projects may have repositories of one name. Without it a name is one of
  the agent's own project. A frame of an unknown type is dropped with a DEBUG line, and the socket stays open.
- **`internal/daemonhost`**: the control socket (`/workspaces/daemon/{id}`), the registry of
  connected daemons, the tunnel (`/workspaces/daemon/stream/<nonce>`) and `Client`, the typed
  calls into a daemon's API. Other packages use `Registry.Live`, `Registry.Listen` (connect, each
  frame, disconnect) and `Client.Do`. `daemontest` is a fake daemon for tests.
- **`internal/refs`**: every route takes readable ids beside the technical ones: a work item by its
  qualified id (`qits-123`), a project by slug or name, a repository by name, and an agent by a
  work item: the one ACTIVE agent dispatched on it, else the one it is assigned to (its open claim). `refs.Wrap` resolves them after the role check and
  before the handler, so the handler's own checks see the resolved object. An id nobody has is 404,
  an ambiguous one 409 with the choices, and 503 when the owning service cannot be asked. A new
  route that takes such an id gets a line in `routes` (`internal/refs/wrap.go`). An agent dispatched on an item is
  selected by the qualified id qits-projects answered for its item (`work_qualified_id`), never by the
  one its dispatch gave (`entity_id`); only when none has it is qits-projects asked, and then the claims.
  `stop` and `discard` by an item are 409 `AGENT_HOLDS_OTHER_ITEMS` when the agent holds other open items, as
  `ListHeldWork` of qits-projects says (503 when it does not answer): nobody would work on those afterwards.
  The agent's id always works, and `restart` always, for the agent stays (qits-5592). A request may name 50
  things; a text that cannot be an id (`lifecycle.PathRef`) is asked of no other service.
  A body field with an id is given once and in its own case, else 400: the check and the action
  read one value. A desk bound to a project is refused an item qits-projects does not know.
  In `references` an item nobody has matches no agent, so the others keep their answer.
- **Two ids of one thing** (`internal/workids`, qits-4935): the service finds its agents, claims and
  waits by the readable ids, the item's qualified id and the project's slug, compared as qits-projects
  writes them (lower case). An item's UUID is written too. It decides for a row without its qualified id,
  and for a caller that names the UUID alone; the queries say so themselves (`workids.Ref`). So an item
  named by its qualified id is looked up only while such a row exists, or where its UUID has to be
  written. What cannot be looked up then is an error (503, or the event stays owed), never "no such
  agent". A wait's selection may name an item at `entityId` by either id: the event is read both
  ways (`waits/itemids.go`), and its UUID is looked up if it lacks it. `workQualifiedId` stands beside
  `workId` in the events, `entityId` in the answers, and `projectSlug` beside `projectId`, which holds
  the slug in the events too. Tokens hold the UUIDs.
- **An agent's id in its token** (qits-5274): every agent's token, also a standing agent's, a desk's or a
  refinement session's, has the claim `agent_id`, the agent's UUID. It is for display and links. No
  right here depends on it, but a token without the claim `project` whose `agent` and `agent_id` differ
  gets none of the rights of an agent without a project (qits-5427). qits-projects decides by it for one
  case: a `project-agent` token without the claim `project`, and only when it is the id of an active
  standing agent here. The claim `agent` is only a workspace agent's, and services decide by it. A
  qits-idp that refuses `agent_id` is asked once more without it (a WARN). A token from before has the
  claim after its renewal (`qits agents renew-token`).
- **An item without its UUID in qits-projects' answers** (qits-4935) is known by its qualified id; an
  answer with neither id is an error. A UUID that is said is still written to the rows. A row that names
  its item by the UUID alone is then met by asking qits-projects for that UUID and comparing the
  qualified ids. The token of a refinement session needs the UUID in its claim `entity`, which
  qits-projects compares: without it the session is not started, and its start refusal says why.
- **A project's UUID** (qits-4964) is read from qits-projects in one place, `ProjectsClient.ProjectID`:
  the claim `project` of a token (unless its kind goes without: "Tokens without a project"), the daemon's environment
  and the name of the session volume have it, and of a new project nobody else tells it. Everything else goes by the slug;
  `ProjectsClient.ProjectSlug` reads the slug of a UUID that a token or a request names. Both keep what they
  read for good, and ask this service's own rows first: a desk's and a named agent's hold the UUID in
  `token_context`, beside the slug. So a project without such an agent cannot be looked up in a new process
  while qits-projects is away.
- **The project of an agent and of a wait** (qits-5404) is `project_slug`: who declared it. It finds them, keeps
  names apart and stands in the answers and events, but gives no right of its own. The columns with its UUID are
  gone since V0045, which refuses, and with it the start, while an ACTIVE agent or an OPEN wait has no slug or the
  unique index on the slug is missing. Never roll back below 2026.1227.161351: from that version on the service
  looks whether the columns are there, an older one needs them. An ended row may lack the slug, when qits-projects did not know
  its project any more. `agent_wait.project_unknown_at`, which marked such a wait, is used no more.
- **The readable ids stored beside the UUIDs** (`internal/readableids`, qits-4935):
  `agent_worktree.work_qualified_id` and `token_entity_qualified_id`. Each
  is what qits-projects says of the UUID beside it; `entity_id` of an old agent is only what its
  dispatch said. A row written without one gets it within about a minute: one replica at a time asks for 20
  items a batch, living agents first. An id qits-projects does not know is marked on the row
  (`readable_id_unknown_at`) and not asked for again. The gauge
  `qits.workspaces.readable_ids.missing` counts the rows of living things that lack one, by `row` and
  `state` (`pending`, `unknown`), and a change is one INFO line. The unique indexes on the readable ids
  (V0018, V0019) stand beside those on the UUIDs; one that existing rows violated is left out, which is
  a WARN at the start.
- **A repository** (qits-4935) is the pair `store.Repository`: its UUID and its project's slug with its
  name. Two are the same by the UUID where both have one, else by the slug and the name. A name can
  change and be another's later, so it never outweighs a UUID. `Key()` is what a lookup takes: the
  UUID, or `<project>/<name>`. The statement of a project's
  agents (`projectSlug`, `repositoryName`) and the branch sweep (`projectSlug`, `name`) take the name;
  `repositoryId` and the sweep's `id` are deprecated and decide when both are said. A name without its
  project is 400. While the git host cannot say which repository is meant, the sweep deletes nothing.
- **The names of repositories stored beside the UUIDs** (`internal/readableids/repositories.go`):
  `repository_project`, `repository_name` and `repository_named_at` on `workspace`, `agent_worktree` and
  `agent_branch`. The filler asks the git host about rows without a name and marks one it does not know
  by `repository_named_at` alone, to ask again after a day. A repository of the platform that was deleted
  stays without a name; its rows keep apart by the UUID. `RepositoryRenamed` (listener
  `qits-workspaces-repository-names`) moves the names: a row with a UUID gets the name the git host says
  now, one without follows from the old name. A project's slug and an item's qualified id never change.
- **What an answer says of a repository** (`AgentDto`, `Branch`, qits-4915): `repositoryName` and
  `repositoryProjectSlug` from one lookup at the git host, kept ten minutes; or `repositoryGone`, only
  when the git host answers 404 with its code `no-such-repository` for the UUID; or none of them, and
  then nothing is known. Never take the last for a deletion: qits-projects closes work items by it. What
  is gone is not kept, so it costs one call an answer.
- **A row without UUIDs** (V0021 to V0025, qits-4935) is allowed and read by every part of the service,
  but the first version with them writes the UUIDs everywhere. The version before it cannot read a row
  whose `repository_id` is null, so UUIDs may be left out only once a rollback goes to a version with
  V0025.
- **Nothing creates an agent for one item any more** (qits-5425): `POST /agents` and `POST /agent-dispatches` are
  gone. Those that stand in the database (`kind` `WORK`) go on, with their turns, marks, restarts and cleanup, until
  they are removed; the tests create them with `internal/agents/item_agent_test.go`.
- **`internal/daemonproxy`**: `/workspaces/container/<id>/…` and `/workspaces/agent/<uuid>/…`,
  HTTP and WebSocket, forwarded through the tunnel with the service's bearer.

Who reaches what, beyond the roles:

- **Control socket**: `qits:system` any workspace; a `qits:agent` caller only the workspace whose
  token has its subject, else 403.
- **Tunnel**: the nonce is single use and lives 10 s. A workspace that holds a token needs that
  token's bearer on the dial-back; anything else is 404.
  Every connection is a stream of its own, so an answer that breaks off ends only its stream: other
  calls and the daemon's control socket go on, and the next call uses another stream.
- **Container proxy**: `qits:system`, `qits:admin` and `qits:admin-agent` any workspace; an agent
  the workspace bound to its subject, or the one its live agent runs in.
- **Agent proxy**: an agent only itself; the desk (`qits:desk`, `qits:desk-admin`) only GET, and no
  WebSocket. `POST …/images` (a person pastes an image into the terminal, qits-5041) is for those who
  may open the terminal. The daemon checks the image: at most 20 MB, a PNG or a JPEG. An older daemon
  answers it 404 with the message `No such endpoint`; a missing agent is another message or has a
  `code`.
- **No Origin check** on the control socket or the tunnel, as in Java. The daemon sends Origin
  `https://<the host it dialled>`, and behind the edge Host was the service's own address, so the
  check refused every daemon (qits-3342).

Every refusal on these four routes is one WARN line, `refused: <reason>`, with the route, path,
status and, where known, subject and workspace (`internal/refusal`). That covers the role check's
401, 403 and 503 too. What a proxy forwards from a daemon is not a refusal.

## Workspace lifecycle

`internal/lifecycle` (qits-3341) runs a workspace slot on an execution target through a qits-system
WORKSPACE lease, as the Java service's TARGET path does; `internal/workspaceapi` serves its routes.

- **Start** mints the slot's qits-idp token, asks for a lease with the container's spec, and leaves
  the row QUEUED. The lease's changes (qits-system's live stream, the `TargetLeaseChanged` listener for
  the outcomes, and the reconcile every 30s) move the row: PROVISIONING, RUNNING once the daemon dialed home and provisioned, STOPPED,
  FAILED. qits-system out of reach is 409 `TARGET_UNAVAILABLE`; a lease refused for good fails the
  row `TARGET_REFUSED`.
  A start whose row the other process of a deploy already wrote RUNNING ends well and announces nothing (qits-5490).
- **Two processes, and a restart during a start** (qits-5492, on a lease qits-5566): every process that sees the
  container run waits for the daemon, whoever started the workspace, so it is RUNNING only after its checkout. The daemon is connected to one of
  them and repeats its result on every connection; `daemon_connected_at` tells the other one that it is not
  missing. The process that is overtaken ends its narrated start at its watch's next pass. A daemon before
  `2026.1227.100225` does not repeat its result: a process that did not start the workspace takes its
  connection as the result. On a lease, a process that did not ask for it calls the daemon missing only once it
  has run for two minutes itself: the other one may be of a release that does not write `daemon_connected_at`.
  A start whose daemon was connected and says no result ends after `QITS_WORKSPACES_PROVISION_TIMEOUT`.
- **The leases live** (qits-5566, `internal/lifecycle/livefeed.go`): `QUEUED`, `GRANTED` and `RUNNING` come over
  qits-system's `GET /system/api/live`. During a deploy both processes hear them, so the one that asked for a
  lease follows it; another one does only two minutes after its own start and the lease's request. Before,
  the daemon's connection to it, or the reconcile, moves the row. An outcome of the stream waits 5s, so that its event is applied first; it counts where
  the event was missed. A state that comes twice or late changes nothing. Without the stream (an older
  qits-system, a lost connection) the events and the reconcile move the rows.
- **Two starts at once** (qits-5219): the row's token and then its lease say which start has it. A start
  that finds another one's leaves the row, the events and the agents alone. A start that ends without a
  lease writes why on the row, FAILED or not. One that died with the service in between is found by the
  lease reconcile after `QITS_WORKSPACES_LEASELESS_GRACE`: `WORKSPACE_START_LOST`.
- **The agent configuration** (qits-5154), with the agents' prompts and MCP servers, is fetched from
  qits-projects at every start. A fetch is tried again for `QITS_WORKSPACES_AGENT_CONFIGURATION_PATIENCE`,
  each attempt for 5s at most. When it still fails, the workspace of a project's own agents is FAILED with
  `AGENT_CONFIGURATION_UNAVAILABLE`, and the scheduler starts it again. Every other workspace starts without
  it and says why in `agentConfigurationError`, as its agents do, until its next start. A standing agent's
  first turn is not said without it: the agent starts on a later pass.
- **A daemon that connects late** (qits-5438), after `QITS_WORKSPACES_PROVISION_CONNECT_TIMEOUT`: the row is
  FAILED with `no workspace-daemon dialed home within …`, but keeps its container. When the daemon does
  connect, the row goes back to PROVISIONING and the start ends as any other. FAILED for another reason
  stays so. For `QITS_WORKSPACES_LATE_DAEMON_GRACE` the agents stay there and do not start it again, unless
  the container is seen ended; a person's start is served at once. An ad-hoc workspace is not taken over.
- **A work agent whose workspace failed before the agent started there** (qits-3002, qits-5440) is queued, and
  the scheduler starts the same workspace once more, which keeps its volume and the partial clone in it. When that
  fails as well, of whatever cause, the agent gets another workspace, where the same holds.
  `QITS_WORKSPACES_AGENT_PROVISION_FAILURE_LIMIT` (3) failures of one cause in a row stop the agent and block its
  item: so it tries workspace 1, 1, 2 and stops. From the second failure in a row on it pauses, 1 minute and then
  twice as long each time, up to 30 minutes.
  - It gets another workspace at once when the error reads as a damaged clone, when the workspace's node refuses it
    (full, away or removed: the volume is on that node alone), and when another agent works there. No workspace
    where one of its last failures was is chosen for it again. The log, the agent's `startRefusal` and an
    `AgentRequeued` say why a workspace was given up.
  - The failures are on the agent's row; the pauses, and that a start in place was asked for, are in memory. After
    a restart of the service the next start comes without a pause, and one start in place may be made again.
  - An agent never joins a workspace where another live agent, a stopped one too, has the same wrapper branch
    checked out: it gets a workspace of its own and waits for nobody.
- **A stopped workspace is started for its agents** when there is something to do in it (qits-4237, qits-5463):
  - *A work agent with a turn to hear*, and a standing or a project agent always. A work agent that ran and has
    nothing to hear stays RUNNING there without a phase, wherever it ran, until a turn or a restart.
  - *A workspace that is down because its start or its container failed* (qits-5925, qits-5949), also for a work agent
    that ran and has nothing to hear: at once, then after 1, 1, 2, 4, 8, 16, 30, 30 ... minutes, without a last try, whatever
    the reason and also when it changes. That is every FAILED workspace, and a STOPPED one without a lease or a waiting start
    whose `runtimeError` says that a start failed: no room, no answer of nodes-control or qits-system, a lost start or
    container (`DownByFailure`). The agent's `startRefusal` says that it is tried again. A stop leaves no reason on the row, so
    a stop or a removal ends the tries, also over a restart of this service. So does an item that is closed or
    that somebody else holds. A container that ended while its workspace was RUNNING is no failure: that waits for a turn.
  - *The pause* is one for each workspace and all its agents, in memory. A start that works ends it: an agent runs there,
    or the workspace came up and stops later. A daemon that connects before the start fails does not.
  - *A daemon that says that its checkout failed* stays connected and never tries it again. So the FAILED row loses its
    token in the same write, the daemon its connection, and a lease ends; the next start replaces a container on a node,
    or the watch stops it. A daemon that said nothing within `QITS_WORKSPACES_PROVISION_TIMEOUT` may still be cloning: it
    keeps its token and its container for 5 minutes (`QITS_WORKSPACES_LEASELESS_GRACE`) on both homes (nodes and leases)
    and across a deploy even while the daemon is connected to the other process, so neither process starts over it or
    requeues its agents meanwhile. If the daemon reports its provision result during those 5 minutes (including on
    reconnect to another process), a success moves the workspace to RUNNING without restart, and a failure clears its
    token, drops the daemon, ends its lease (or lets the container watch stop it), and starts the tries at once. If it
    stays silent for the full 5 minutes, the reconcile clears its token (and deletes it at qits-idp), drops the daemon,
    ends its lease on qits-system (or lets the watch stop its container on a node), and begins the tries; a container
    that exits or fails on its node within those 5 minutes clears its token at once. A person's stop always wins in
    every case.
  - *A work agent that never ran*, also without an instruction, when its item is open. It never ran when its row has
    neither `command_id`, `session_id`, `started_at` nor `last_activity_at`, and no `started_workspace_id` of another
    workspace: that of its own alone is a start whose answer could not be read. Its phase is PROVISIONING, with the
    workspace's error as detail. The start is asked for as for a turn, so capacity, placement and the limits on
    failed starts hold. Until it runs, the asks pause 1 minute and then twice as long each time, up to 30 minutes; for
    want of room it waits so without an end. No start while a user or another agent holds its item by id, and none
    while the lifecycle starts the workspace by itself.
  - *Its item is blocked* by anybody but the agent, by the same rule as for nudges: no start, and no phase, until the
    block is lifted. The block that this service sets after failed starts counts too, so lift it when you restart the
    agent; a restart itself still starts the agent's workspace once.
  - *The workspace comes up and stops by itself before the agent ran* (its daemon connected, and no start succeeded),
    with or without a turn to hear: a failed start of the agent, counted on its row like the ones above. The next
    start comes after 1 minute, then 2; at `QITS_WORKSPACES_AGENT_PROVISION_FAILURE_LIMIT` (3) in a row the agent is
    STOPPED, its `startRefusal` says why, and its item is blocked. It stays in this workspace meanwhile. The
    agents of one workspace count the same stop. A daemon that is not ready while its workspace stays up is no
    failure, and neither is a workspace without room. The pauses, and that the daemon connected, are in memory.
  - *Somebody stops the workspace* (`stop-container`) of an agent that never ran and has nothing to hear, also when it
    is STOPPED already for want of room or while its start waits: the agent is STOPPED with it, and its
    `startRefusal` says who did it. A restart or a person's turn starts both. Every other agent
    stays as it is, and `delete-container` and a recreate stop no agent.
- **A container that exits by itself before its workspace is RUNNING** (qits-5440) makes the row FAILED, not
  STOPPED: a failed start, with its pause and limits. One that exits later, or that somebody stops, is STOPPED.
  An ad-hoc workspace is STOPPED in either case.
- **Stop** ends the lease. **Delete** ends it, waits for it to end, and purges the work volume.
  **Recreate** is a delete and a new start, refused while an agent's worktrees may hold unpushed
  work, and while an agent is in a turn or has background work running (`AGENT_BUSY`; the message says
  which). An agent of a project's workspace that asks for its own (qits-5215) is always in a turn, so
  being busy does not refuse it: the request is recorded on the row (`recreate_requested_at`, `_by`; the
  answer's `recreateRequestedAt`), and the scheduler carries it out once no agent there is busy
  (`renewProjects`): it ends the lease, keeps the work volume, and the agents go on with their sessions
  in the new container, also on the same image. Whatever ends the container clears the request. Every
  other caller is served or refused at once. **Discard** abandons the row and lets the lease go.
- **Work in the base clones** (qits-5499). `/workspace/base` goes with the workspace, so work there that never reached
  the git host counts like that in an agent's worktrees. The daemon looks for it, and this service tells it what it
  knows, with `whole` on the cleanup check:
  - *A recreate that gives the workspace a new `/workspace`* asks for all of it (`whole=true`), however many agents are
    there: the base clones, and agent directories that this service forgot. The refusal names them "outside of them".
  - *The last agent goes* (a discard, an ad-hoc agent's removal, or the cleanup sweep): `whole=true` when no other live
    agent here can have a worktree. While others can, and in a standing or project workspace, which stays, the parameter
    is left out, and the daemon goes by its agent directories.
  - *The recreate that a project's own agent asks for* keeps the volume or directory, so only work in the agents'
    worktrees refuses it (`whole=false`), as when only being busy is asked for.
  - *A daemon from before that* ignores the parameter. A recreate is then served or refused by the agents' worktrees
    alone, as before, and the log says so.
  - *Not covered*: a recreate of a workspace whose daemon knows no agent; its old `/workspace` stays for a week, or is
    purged as below. **Delete-container** and **discard** of a workspace, and every `force`, check nothing.
- **Sweeps**: the lease reconcile with the lease-less stop (30s), the sign-ins of the targets (5m),
  the stale-resolver refresh (5m), the token reconcile (1h and at start).
- **Telemetry of a workspace** (qits-5124): the token of the container (its `QITS_TOKEN`, not an
  agent's) has the claim `workspace` = `<project slug>/<repository name>/ws-<id>`, by which
  qits-observability knows who sends. It is minted at every start; nothing renews it in between. The
  claim is left out when a name is unknown or does not match `[A-Za-z0-9._:@+-]{1,128}`, or the whole
  is longer than 256: qits-idp would refuse the token. `QITS_WORKSPACES_TELEMETRY_ENABLED=false`
  turns the daemon's sending off. A release or the switch restarts nothing: a running workspace gets both at its
  next start.
- **Events**: `WorkspaceStarted`, `WorkspaceFailed` (and
  `WorkspaceRemoved` for qits-3344), with the Java payloads. A stop is no event (qits-5603): the open
  pages hear it on `GET /workspaces/api/live`, and the log says who stopped the workspace and why.
- **Owner**: the leases are `qits-workspaces-goservice`'s. qits-system admits the owner only once its
  tenants setting names it (`qits.system.targets.tenants.qits-workspaces-goservice=WORKSPACE`).
- **Daemons**: `daemonhost.Registry` tells the lifecycle a daemon connected, its provisioning
  frames and its disconnect (`lifecycle.DaemonWire`). The agent machinery (qits-3344) is not wired
  yet.

## Placement through nodes-control (qits-5341)

A workspace's container has one of two homes, the row's `home`: a qits-system lease, as above, or a
container that nodes-control (project nodes, its contract's section 14) places on a node. The lease path
is unchanged and stays the default.

- **Which home.** The table `placement_node` lists the nodes, by their names (a renamed node stays in it, qits-5997), in the order they
  are tried, or `*` alone for every node with Docker (the most free memory first). Empty, the default:
  every new placement is a lease, exactly as before. `GET /workspaces/api/placement-nodes` reads it (any
  role, `qits workspaces placement-nodes show`); `PUT` replaces it (`qits:admin`, `qits:admin-agent`,
  `qits:desk-admin` of the platform's desk, `qits:system`; `… set ws-proof,other` and `… clear`). A
  name nodes-control does not have is 400 `INVALID_PLACEMENT_NODES`. Each new placement reads the list.
  A row placed on leases (every row from before V0031) stays there until it ends or its container is
  deleted; a row placed on a node stays there whatever the list says, until its placement is given up.
  An ad-hoc workspace is never placed on a node, and its lease is kept here ("Ad-hoc agents").
- **The registry login** (qits-5487, `internal/lifecycle/imagelogin.go`). A node that does not have the image pulls
  it with the login of the request, so each request has one: the preparation, the filling, the cleaning of ended
  directories and the workspace. It is a new token, commissioned at qits-idp with the kind `image-pull` and the
  subject `tok-image-pull-…`; the preparation and the filling of one start share one, so that nodes-control pulls once
  for both. qits-idp gives that kind no role, so it can pull and not push. As every valid token it reads the whole
  registry and what else is open to any caller. It lasts 30 minutes; that of a preparation, a filling or a cleaning
  is deleted when its containers have ended, and the commission reconcile deletes the others. A node has 9 minutes
  to pull the image; a start whose pull takes longer fails. It is in no log, table, event or answer.
  When none can be had within 5 seconds the request goes without, with a WARN: the node may have the image.
  nodes-control keeps the login, sealed for the node, and uses it again when it starts a container by the old
  request (`gone`, or a node that was away). When the image is gone by then too, that pull is refused; the row then
  waits, and a new request with a new login follows by itself. After a reboot the same container starts, without a pull.
- **Start.** Before each start a preparation container runs on the node (the workspace image, uid 1000,
  `restart: no`, at most `QITS_WORKSPACES_PREPARE_TIMEOUT` once the node has the image, 9 minutes with its pull): it makes the session files and directories
  in the session volume and the first-run keys of the credential volume, as the runner's
  helper does (`internal/lifecycle/prepare.go`). It fails the start with its last log lines. Then the
  container is requested, pinned to the node: the same image, user and environment as a lease's spec,
  `CLAUDE_CONFIG_DIR=/claude-home/.claude`, the tokens, trust anchors and agent configuration as
  `secrets`, `--init`, 1 GiB `/dev/shm`, `QITS_WORKSPACES_CONTAINER_MEMORY_MB` (`…_PROJECT_CONTAINER_MEMORY_MB` for a project workspace), its own volume
  `workspace` at `/workspace`, and the runner's shared volumes on that node by their Docker names:
  the credential volume qits-system reports for the target (else `qits-system-runner-dot-claude-<id8>`)
  at `/claude-home`, `…-m2-<id8>`, `…-pnpm-<id8>`, `…-node-git-<id8>` (read-only at `/run/qits-node`),
  and one `subpath` mount per session file of the session volume,
  `qits-system-runner-sessions-<UUID of a project>-<id8>`. `<id8>` is the node's id, cut to 8. The row is
  PROVISIONING, then RUNNING once the daemon provisioned, as on a lease.
- **The session volume** (qits-5404, `internal/lifecycle/sessions.go`). Workspaces of every project share that of the
  project `qits`, under the name it always had, so no conversation there moved. What an agent of any project said is
  readable in all of them, by the owner's decision. Two kinds of another project's workspaces keep their own project's
  volume, as Claude's memory of two projects would mix there (`SharesSessions`):
  - One that is not filled from the mirror. Claude names its memory after the path of the base clone, and only
    `/workspace/base/<slug>` names the project. A workspace on a lease is never filled, so `spec.project` is its own
    project: the name of the volume and nothing else. The lease itself has no `projectId`.
  - That of the project's own agents. They start in the base clone, where the daemon copies the memory of the former
    `/workspace` into the project's.

  A container keeps the volume it was made with. When an agent's next one has another volume, a Claude session comes back
  from the held copy (`transcripthost.Restore`); an agent of Kimi or Antigravity starts a new session, as after a move to
  another node, and the old one stays readable here.
  **Rolling back** below this version: first end the workspaces of other projects. The version before
  syncs every folder, so with a container on the shared volume it copies the memory of `qits` into that project's rows, and
  that project's files from before the filling into the volume.
- **No space.** A node without the memory (`no-space`) or unfit (`node-unfit`) passes the start to the
  next. When none takes it the row stays STOPPED with `no space available: …` and the best free MiB, the
  start is 409 `NO_SPACE_AVAILABLE`, and nothing is queued: the agent scheduler does not hold workspaces
  back for qits-system's slots while nodes are listed, and asks again on a later pass. Where the percentages of
  a node apply, the start waits instead: see "The memory percentages of a node".
- **The desk's capacity.** `GET /workspaces/api/capacity` (any role, `qits workspaces capacity`) says
  how many more workspaces can start now, in the shape of qits-system's
  `GET /system/api/targets/capacity?slotType=WORKSPACE`, which qits-projects read before and reads
  here now (`grantable`, `held`, `queued`, `targets[]` with `name`, `held`, `grantable`, `detail`, plus
  `home` and `freeMb`, and `memoryMb` at the top). qits-system's capacity is per target, so a target a
  placement node names (with `*`, every node nodes-control has) leaves its part, and the node counts
  instead: no machine is counted twice. A placement node with Docker and current resources grants
  `floor(free / QITS_WORKSPACES_CONTAINER_MEMORY_MB)`, where free is its available memory less, for
  each container there that takes memory (pulling, starting, running, restarting, stopping, ending, or
  waiting while wanted running), its limit less what it uses, never below 0: nodes-control's own rule.
  A listed node away, in maintenance, without Docker or unknown grants 0 and says why.
  `held` is the lease targets' held leases plus this service's workspace containers that take memory on
  any node (a node that holds one and is no placement node is a row granting 0). A listed node's row
  `held` also counts the held WORKSPACE leases of the qits-system target it replaces (this service's own
  live lease rows on it when qits-system does not answer), so it is the number of workspaces running there. Without placement nodes
  it is qits-system's answer as it is, and 503 `CAPACITY_UNKNOWN` when qits-system does not answer; with
  them nodes-control has to answer (else 503), and a qits-system that does not answer leaves a row
  `qits-system` saying why. New workspaces go only to nodes while nodes are listed, so then only the
  nodes count toward `grantable`: the lease targets stay rows with their own `held` (counted in `held`)
  and `grantable`, their detail starting `not used for new workspaces while placement nodes are listed`.
- **What a node keeps for qits-system** (`releaseReserveMb`, `partitionMb`). qits-system does not see
  nodes-control's containers, and nodes-control does not see the runner's: on a node that is also a
  qits-system target (ws-proof, ubuntu-16gb-fsn1-1 during the move) qits-system goes on granting release
  leases within the target's release budget, and the workspace leases still running there finish under
  the runner. So such a node is split statically, as the runner sizes its slots: its
  `memory.memoryMaxBytes` less the release budget (`releaseMemory.total`, read as MiB) and the node
  reserve (`memory.nodeMemoryReserveBytes`; together `releaseReserveMb`), less each live workspace lease
  of this service there at its limit (`QITS_WORKSPACES_MEMORY_LIMIT`, 6g), less each container of
  nodes-control there that takes memory at its `memoryMb` (every consumer's, preparation containers
  too), is `partitionMb`. A workspace's room there is the smaller of `partitionMb` and the measured free
  memory above, and it grants `floor(room / memoryMb)`. Every one of those containers has a hard memory
  limit and releases stay inside their budget, so the partition is safe without knowing anybody's
  current use, which no qits-system API this service may call tells (a lease has `memoryPeakBytes` and
  `memoryLimitBytes`, a target's usage is the node's); nothing is counted twice. The measured free
  memory still guards against what runs outside both, such as the runner, the platform services or a
  container over its share of the page cache. The lease workspaces still running on ws-proof are seen by
  nodes-control only through their current use; here they count at their whole limit, and they are what
  limits ws-proof during the move: memoryMax 42 GiB less 20000 MiB of release budget and 2 GiB of
  reserve leaves 20960 MiB, three workspaces of 6 GiB, and three lease workspaces still there leave
  none. Without `memoryMaxBytes` the whole release budget, the reserve and the leases' limits come off
  the measured free memory instead. A node is given no room at all when qits-system cannot tell its
  targets (`GET /system/api/targets`), which the row says. The capacity and every start use the same
  rule: a start passes over a node without the room before asking nodes-control anything there
  (no-space, with the figures in the message).
- **Stop** stops the container; its volume stays, and the next start asks for it again with the same id
  on the same node. **Delete**, **recreate** and the end of the row give the placement up: nodes-control
  ends the container, and deletes its volume after a week. The lifecycle's `GiveUpPlacement` does the
  same.
- **A start that waits** (qits-5432, `internal/lifecycle/waitingstarts.go`). A container that was given up
  counts for its whole memory until its node has ended it. So a **recreate**, and a start right after a
  delete, answers at once and waits until the old container has ended, or 2 minutes; then it is tried with
  the memory counted as ever. While it waits the row is STOPPED with `queuedAt` set, and `runtimeError`
  says for what. Refused for room, it goes on waiting and is tried again at most once a minute; any other
  failure is that of an ordinary start. A stop, a delete or a discard ends the wait. It is on the row
  alone, so a restart of the service does not lose it. A new workspace's start does not wait: it is
  refused at once, but for a node whose percentages apply.
- **The image first** (qits-5834, `internal/lifecycle/imagefirst.go`). A container that runs is stopped for a new one only once the node has
  the new image: at the renewal of a desk, at the recreate that a project's own agent asks for, and at a recreate by anybody else, there on the
  node where the next container would go. nodes-control has no call for a pull, so a job of 16 MiB (`ws-<n> image preparation`, no volume, no
  secret but the registry login) is requested with the image and ends at once. It gets 9 minutes, and is given up afterwards.
  - *Nobody waits for it*: the scheduler of the agents asks `ImageReady` in each pass and goes on. A recreate answers after 10 seconds at most; the row is
    then still RUNNING, its process tells the rest, and what happened to the workspace meanwhile goes first (a stop, an agent that works).
  - *It fails, or does not end in time*: the old container runs on. A renewal is tried again every 5 minutes, and the row's `runtimeError` says `not renewed
    yet: …`, with one WARN for each new reason, also when the row says something else, which stays. The text goes when the desk is renewed, or when the image
    goes back to the one that it runs. A renewal that is put off for 3 hours gets an issue in the desk's project, once (`desk_trouble`, kind `RENEWAL`), which
    is resolved when it is over. A recreate is 409 `WORKSPACE_IMAGE_NOT_PULLED`, or its process fails, and has to be asked for again.
  - *A recreate that ends without a new container* once its pull began (the pull, an agent that began to work, a maintenance, the end of this service) says why in
    `runtimeError`: `not recreated (asked for …): …` (qits-5924), since its answer may have come long before. It replaces only an older one and the text of a killed
    agent, and goes with the next recreate or renewal that works, and when the container ends. The open pages are told of it, and of `not renewed yet`.
  - *No memory for the job*: it is not requested while the node has less than 16 MiB free, or while a desk waits for memory there. A recreate then goes as
    before, with the pull after the stop. A renewal waits for an hour, and then goes that way too, if the node has the memory for the workspace again; what the
    old container uses counts as free for that.
  - *The node of the old container is away or cannot be measured*, or nodes-control or qits-system does not answer: a recreate is refused with the same 409, and
    the old container stays, since nobody could tell what becomes of the next one. It can still be stopped.
  - *The old way*, the stop before the pull, is left where there is no memory for the job, where no node can take the next container now, and for a workspace that
    is on a lease or goes to one. Each is in the log with its reason.
    When nodes-control itself refuses, the old container runs on.
  - *A restart of this service during the pull* leaves the old container running. The scheduler begins anew; a recreate has to be asked for again, and
    the row says so, except after a crash. Once the old container is being given up, the end of the service waits until the next start is noted.
  - The log line `a workspace has a container again` has the time `without` one, from the stop until the next one runs.
- **The watch** reads this service's containers every `QITS_WORKSPACES_CONTAINER_RECONCILE_INTERVAL`:
  running is PROVISIONING until the daemon provisioned, then RUNNING, exited or stopped STOPPED (exited
  before it was RUNNING: FAILED), failed FAILED with nodes-control's problem, `outOfMemory` is told to the agents as on a lease. A container
  that went (`gone`) is started once more; gone again within 5 minutes is FAILED. Of two processes that see it gone one starts it again: it first writes
  the next generation on the row, and the other one leaves what it saw of the generation before alone (qits-5836). If that process ends before it asked,
  the container is started again after the 5 minutes. A node away is left
  alone, and `runtimeError` says `node away`. A container nodes-control does not know any more is
  STOPPED without it. The answer shows `home` and `node`. A container that was granted and that no start recorded on its row
  (it was taken back, or an answer was lost; qits-5839) is given up and binds the workspace to nothing: only a recorded one sets the node.
  The next start takes another container, on any node, with the directory that was filled or in use.

### The maintenance windows of a node (qits-5833)

nodes-control's contract, section 14.13; `internal/lifecycle/maintenance.go`. While a window holds, its node takes no new container and starts no
stopped one. One that stops the containers keeps their memory and starts them again at its end.

- **A workspace that a window stopped** (`stoppedByMaintenance`) keeps its state and its token. Its `runtimeError` says `stopped by the maintenance of
  node <node> until <time> (<reason>)`, and follows a window that is made longer or ends early. When the container runs again the text goes, the daemon connects, and
  the agents are started again with their sessions. That is read at each look of the watch, so it holds over a restart of this service, for two
  processes, and for a machine that is off during the window. A start that waits for its daemon does not fail in the window, and has all its time after it.
- **A person can end it during the window** (`qits workspaces stop <n>`): nodes-control then does not start it again. A container that is given up
  or stopped there during the window is STOPPED here, as at any time.
- **A start on such a node** is refused with `node <node> is in maintenance until …`, and nothing is requested there; where the percentages apply it
  waits. A new worker is refused in the same way when no other node has room. A container that went during the window waits for its end.
- **A renewal and a recreate wait**: they do not end the old container, since the next one could not start. The renewal says `not renewed yet: …`, the recreate is
  409 `WORKSPACE_IMAGE_NOT_PULLED` with the reason.
- **The desk** goes to another node of the list when that has room now and the maintenance goes on for another 15 minutes at least, or without a known end. It begins there with a new
  `/workspace` and without the sessions and the memory of its agents, which are on the node, and does not come back by itself. Else it waits like the others.
  After 5 minutes there is a WARN and an issue in its project with until when (`desk_trouble`, kind `MAINTENANCE`), which is resolved when it is over.

### The memory percentages of a node (qits-5808)

An admin can switch on, for a node, that nodes-control gives each service a percentage of its memory (contract section 14.11 of
nodes-control-goservice; `allotmentsApply` of the node). `internal/lifecycle/allotments.go` works with them. On every other node, and with a
nodes-control from before them, all of the above stays as it is: `GET /nodes/api/allotments` is not even called.

- **Workspaces are permanent containers** and never go past the percentage. **The containers that prepare, fill and clean are jobs**
  (`job: true`, on every node; an older nodes-control ignores it): they may, while memory is free.
- **No split there.** What a workspace may take is this service's own row, `newPermanentMb`. The release budget, the node reserve and the
  leases of qits-system do not count, `releaseReserveMb` and `partitionMb` of the capacity are null, and `freeMb` is what nodes-control
  has free for containers. So the percentages have to leave the releases their part. The row is that of `QITS_RESOURCE_IDP_CLIENT_ID`,
  the subject of this service's token. Without a row the workspaces get nothing there.
- **A refused start waits**, also that of a new workspace and of a container that went: the answer is 409 `NO_SPACE_AVAILABLE`, and the row
  has `queuedAt` and says why. The first try prepares and fills the workspace, though it has no room yet; the next ones, for an hour,
  only ask for its container, always with the same id.
  - **The memory of the node is the reason:** it is asked for again every 2 minutes, though there is no room. nodes-control keeps this service's turn
    for 3 minutes, in which services past their percentage get nothing new there. Once there is room, it starts within about a minute.
  - **The percentage is the reason:** no asking helps. The start waits for the row, which is read every
    `QITS_WORKSPACES_CONTAINER_RECONCILE_INTERVAL`.
  - Between two tries there is always a minute, whoever asks. A start within it is answered with the reason of before.
  - `too-large` fails the start (`WORKSPACE_REQUEST_TOO_LARGE`), as asking again does not help.
  - The turn lasts for hours too. After an hour the workspace is made ready anew, right after a refusal and not before the next request.
  - A start under way while the percentages are switched on waits like any other, and so does one when nodes-control cannot say just then
    whether they are.
- **The longest waiting start goes first** (`internal/lifecycle/precedence.go`). What it needs is kept for it on **one** node: the one of its nodes
  that has the most room for it now, and at the same room the first in their order. No later workspace takes anything there
  meanwhile. Every start that came later gets only what is beside that, so smaller ones that keep coming do not starve a worker. A node keeps
  for one start. One that can never fit, that is, whose memory is more than the percentage leaves beside the desks, is passed over and blocks
  nobody, and so is one that no node can fill now. **It holds back others until it has waited for an hour** (`queued_at`). Then they pass it; it still waits
  and starts when it fits, tried before those that came later. Its name is in the `runtimeError` of the others; stopping it lets them go on.
  **A start that still waits after its hour is reported** once, by a WARN and an issue in its project: which workspace, how much memory, on which nodes
  and what helps: to stop another workspace only when one has memory on those nodes, else to raise the percentage when that is too small on
  all of them, or to look at `qits nodes allotments list`, which counts swarm services too (`passedAdvice`, qits-5970). The issue is resolved when it starts or does not wait any more.
- **What a person sees:** `runtimeError`, the refusal and the capacity's `detail` have the sentence "The percentage of the workspaces on node
  ws-proof is the reason, not its memory", or "The memory of node ws-proof is the reason, not the percentage of the workspaces".

### The desk comes first (qits-5823)

A project workspace, the desk's, gets its memory before every other workspace, on every node, with or without percentages.

- **While it has no container that runs, its memory is kept for it** (`QITS_WORKSPACES_PROJECT_CONTAINER_MEMORY_MB`) on the nodes that it may go
  to: after a recreate, a renewal to a new image, or when its container went. Any other start gets only what is beside that, and
  does not ask nodes-control for its memory otherwise. It is refused or waits as on a full node, and says that the desk goes first. Where the percentages apply
  it asks for its own memory and the desk's together: that is refused while only one of them fits, and keeps the turn there, also while the desk itself does not ask.
- **The desk's memory may become free at any moment**, also between the measurement of another start and its request. So that start asks for the desk's whole
  memory on top, also while the old container still has it, and does not ask while the percentage is too small for that. A desk whose container goes by itself
  just then is seen after the grant: the other container is stopped again, and its start waits. The same whole is asked for on top for the longest waiting start.
- **A desk that failed keeps its memory for 15 minutes** from the first failure on. Then others get it. When its next start finds no memory, it comes first
  again until it has some; when that start fails too, the 15 minutes do not begin anew. They do once it ran, however short, or was stopped.
- A container that went, of another workspace, is started again without a look at the split, as ever. Only when it would fit but for the desk it is not, and then
  its start waits, on every node. It also waits when it got the memory, or the start's answer was lost, and nobody can tell just then whether the desk needs it, or when the stop
  after that fails: the watch then stops the container.
- It is read from the rows and the containers under the node's advisory lock, and the desk's container is stopped under the same lock, so it holds for
  two processes of this service. A desk that is stopped and whose agents are all stopped keeps nothing.
- It holds among the workspaces only: another service can still take the memory.
- **A desk that does not run is reported**, as it cannot tell of it itself: a WARN and an issue in its project, once for each time (`desk_trouble`,
  `internal/lifecycle/deskwaits.go`): when it has waited for memory for 5 minutes, also without percentages, where its start is refused and the scheduler
  of the agents asks again; and when it has failed for 15 minutes. The issue is resolved when the desk has its memory, or runs. What cannot be resolved is
  tried again at every look, with one WARN.
- **A desk that fails 3 times within an hour is reported at once** (qits-5837), however short each failure was: a WARN with all reasons, and one issue,
  "fails again and again". The failures are in `desk_failure`, written with the row, so neither a look that misses one nor a restart loses it.
  - A failure is one time that the desk is down through a fault: it became `FAILED`, or its container ended by itself after it ran. It lasts until the desk runs
    again, so several failed starts in a row are one.
  - No failure: a stop by a person or this service, a maintenance, a node that is away, a start refused for memory, a deploy of this service, a gone container that is started again.
  - The issue is resolved after an hour without a failure, not while the desk is down. While it is open, the one of the 15 minutes is not filed, and it does
    not begin while that one is there. The memory is kept as before.
- **The issue of a desk that waits for memory advises what fits the reason** (`memoryAdvice`): to stop other workspaces only when the percentage is large
  enough for the desk and they have enough on the node, else the nodes, the placement nodes, the percentage or the containers of others. This service has
  those numbers only where the percentages apply and it counted no room itself, so else the issue says "if".
- **qits-projects refuses an issue whose description has more than 280 characters** (qits-5861). So each text is made to fit: the reason and the names of the
  nodes get the room that is left, and a cut ends in "…" or "and 3 more". The WARN has all of it. An issue that is refused is asked for again every 2 minutes;
  the reason is in the log as a WARN when it is new for this trouble, in each process, and at DEBUG after that. New is another status or message; another number in it
  is not.

## Tokens without a project (qits-5404)

Every newly minted agent and workspace-container token omits the `project` claim unconditionally (even when
`qits-toggles` is unreachable).

- **qits-projects is not asked** for the project of a newly minted token (except when a project-agent row has no
  `token_context` of its own). The start of a workspace still needs it, for its lease.
- **Without the claim a delivery desk serves every project**, and its waits and those of a desk session are the project
  `qits`'s (`internal/desk`). Existing old tokens that still carry a `project` claim remain accepted.

## A workspace that is filled from the mirror (qits-5400)

With the toggle `workspaces-fill-from-mirror` of qits-toggles on, a new placement on a node mounts a directory of
that node at `/workspace`, `/srv/qits/workspaces/ws-<id>`, and no volume (`internal/lifecycle/directories.go`).
Every project's wrapper is in it, at `base/<slug>` with its submodules, hard-linked from the node's git mirror.
The daemon then only fetches.

- **The toggle** is asked at each new placement (`internal/lifecycle/filltoggle.go`): the first start of a workspace,
  and the one after a recreate or a delete-container. So a change works at once, without a restart. A workspace that
  has a volume or a directory keeps it over every stop and start. Default off; and when qits-toggles does not answer
  within 2 seconds it counts as off, with a WARN. The toggle goes, here and there, once its default is on.
- **For some workspaces only.** The scheduler makes the workspaces, for whichever agent waits, so there is no person
  to go by. The service asks for the workspace instead: a USER rule names it as `workspace-<number>`. The number
  exists only once the workspace does, and that placement was made as before, so recreate it then. Ad-hoc
  workspaces are not placed on nodes and are never filled.

  ```bash
  qits toggles show workspaces-fill-from-mirror -o json | jq .version     # the version to send; 0 at first
  # for workspace 1000400 alone
  echo '{"version":0,"rules":[{"kind":"USER","value":true,"userSubjects":["workspace-1000400"]},{"kind":"STATIC","value":false}]}' \
    | qits toggles set-rules workspaces-fill-from-mirror
  qits workspaces recreate 1000400
  # for all: {"version":…,"rules":[{"kind":"STATIC","value":true}]}, off: the same with false
  ```

  The rules take `qits:admin` or `qits:desk-admin`. A slot without a running agent is given to the next one, with the
  directory it has: so take the workspace of a trial away at its end.
- **Turn it on only when** the nodes' mirrors are at `/srv/qits/mirror/githost`, nodes-control and its agents
  mount directories (nodes-32), and the pinned workspace image has a daemon that knows the layout.
- **Rolling back.** Turning the toggle off is no rollback of the workspaces that have a directory: they keep it. Never
  roll this service back below the version with migration `V0035` while `workspace_directory` has a row with
  `ended_at is null`. An older one does not know the table: at the next start it mounts an empty volume in place of
  the directory. After rolling forward the directory is mounted again and hides the work made in that volume, which
  nodes-control deletes a week after it lost its container. If it has to be: turn the toggle off, and recreate or
  end every workspace with a directory first, once its work is pushed.
- **Filling.** Beside the preparation container a second one runs on the node, as root, with `/srv/qits` as its
  one mount. Its command is `workspacefill` of qits-integrations-golib, told every project of qits-projects that
  has a wrapper. A wrapper without a commit is left out. What it says, such as a submodule the mirror lacks, is in the start's narration.
- **Its time.** The start does not end with the request that asked for it. After 10 seconds the caller gets the
  row as it is, STOPPED, and the `technicalProcessId` that goes on telling; another start joins it. So
  the scheduler, which makes its starts one after the other, waits 10 seconds for each at most. A start
  that a stop of this service cuts short waits in its row, and the next process goes on with it.
- **Which node.** Only one whose target has `gitMirror` on. Where the mirror lacks a wrapper, or the container
  cannot run, the next listed node is tried. When none is left the start is refused with 409
  `NO_SPACE_AVAILABLE` and says why. A node that could not fill is not asked again for 5 minutes, by any start,
  and one that was busy filling others for a minute. A start that waits is tried again by itself after that.
  Any other failure of the filling fails the start with git's message.
- **Which workspace.** One whose repository is its project's wrapper; any other keeps the volume. So does a row
  that was placed with one, until its placement ends.
- **Stop and start** keep the directory and need neither the mirror nor the toggle. When nodes-control has lost
  the container, the next one gets the same directory on the same node.
- **A renamed node** (qits-5997, `internal/lifecycle/nodenames.go`) keeps its workspaces, their directories and its place in the list. The rows name a
  node by its name, and the table `node_name` has the name of each id. Before each start and every 10 seconds the names are compared with
  nodes-control by the id, and a new one is written to all rows in one transaction. A directory that was in use decides the node of the
  next container, so when its node is not known the start waits with "nodes-control knows none of the nodes …", and never gets an empty `/workspace`.
  A container that came to another machine than the directory, since names changed during its start, is given up, and the start says so. A
  directory in use only ends by an explicit end ("The end" below).
  - **A node that was deleted and joined again** has a new id, also under its old name. The placement list goes on with the name, so new
    workspaces start there. What the deleted one had is under `<name> (before: <id>)`: those workspaces wait, and say so. If it is the same
    machine with its disk, a person says it, and they start with their directories: `qits workspaces placement-nodes same-machine <node>
    '<name> (before: <id>)'`, or `POST /workspaces/api/placement-nodes/same-machine` with `{"node": …, "before": …}` (the roles of the list).
    For a machine that joined under another name, `before` is its earlier name.
  - **Two nodes of one name**: neither gets a workspace until one is renamed, a WARN says which name, and all other nodes work.
  - **Do not rename a node** before the first version with migration `V0064` has run for a minute, nor after going back below it: that one ends the
    directory at the next start. What the older version writes is right for the newer one, so going back and forward needs nothing else.
- **The end.** Recreate, delete-container, giving the placement up and the end of the workspace end the
  directory, in the transaction that takes the node off the row. The table `workspace_directory` keeps where it
  is. It is renamed to `ws-<id>.ended-<time>` before the next filling there, or by the sweep, and **deleted a
  week after its end**. The sweep uses one container per node, and asks a node that is away again on the next
  pass. A directory is renamed in one pass and deleted in a later one. The container deletes nothing that has no `.ended-` in its name. Until then somebody can save work from it.

### The old volume of a workspace that was recreated

A recreate gives the workspace a new `/workspace`. What was in the old one **stays for a week, unused**:

- **It was placed through nodes-control** (`home` is `nodes`): nodes-control keeps the volume, for its
  `QITS_NODES_ORPHAN_VOLUMES_FOR`. `qits nodes orphans list` has it, with `DELETE AT`.
- **It was on a lease** (`home` is `lease`): this service keeps the volume when the workspace goes on through
  nodes-control, and purges it with the sweep a week later (`kept_work_volume`, `internal/lifecycle/keptvolumes.go`).
  `qits targets work-volumes list` has it. A **delete-container** purges it at once, and so does the end of a workspace
  that is still on its lease.
- **It was a directory**: see "The end" above.

The sessions and the memory of Claude are not in it, but on the shared volumes of the node. A recreate that a project's own agent
asks for, the desk for one, only replaces the container: the volume or directory stays the workspace's, and it does
not move from one to the other. For that somebody else has to recreate it.

**Before** the recreate, note `home`, `node` and the container's id: `qits workspaces show 1000400` and
`qits nodes containers list -o json | jq -r '.[] | select(.reference=="ws-1000400") | .id'`. The volume's name on the node is
`nodes-<container id>-workspace`, or `VOLUME NAME` in `qits targets work-volumes list`.

Both ways below need somebody with Docker and root on that node. The variables are gone in a new shell: set `OLD`,
`NEW` and `IMAGE` again there. The checks before each `docker run` are part of it, as Docker makes an empty volume for a
name that it does not know.

**To save some files** within the week. They are then in `/workspace/old` of the workspace, which has a directory:

```bash
OLD=nodes-<old container id>-workspace   # from a lease: VOLUME NAME of `qits targets work-volumes list`
IMAGE=$(docker inspect -f '{{.Config.Image}}' nodes-<container id now>)
docker volume inspect "$OLD" > /dev/null &&
  docker run --rm --user 0 --entrypoint cp -v "$OLD":/old:ro \
    --mount type=bind,source=/srv/qits/workspaces/ws-1000400,target=/new "$IMAGE" -a /old /new/
```

If it says that the source path does not exist, the workspace got a volume after all. Do not make the directory by hand: a later
filling would take it for a filled one.

A git worktree among them does not work yet, as it and its repository name each other by the old path. In the
workspace: `git -C /workspace/old/<repository> worktree repair /workspace/old/<worktree>`, for a submodule's worktree with the
submodule as the repository.

**To go back to the old state as a whole**, with the work in the directory pushed or saved:

1. Take the workspace out of the toggle's rule, and `qits workspaces recreate 1000400`. It gets an empty volume, and
   the directory stays for a week. When it runs: `qits workspaces stop 1000400`. **From here to step 3 no agent may be
   sent to the workspace**, by a prompt or a delivery: that starts it.
2. It has to be on the node of the old volume. On that node, with the id of the container it has now:

   ```bash
   OLD=nodes-<old container id>-workspace   # from a lease: VOLUME NAME of `qits targets work-volumes list`
   NEW=nodes-<container id now>-workspace
   IMAGE=$(docker inspect -f '{{.Config.Image}}' "${NEW%-workspace}")
   # This empties NEW. With NEW the same as OLD it would delete the old work.
   [ "$OLD" != "$NEW" ] && docker volume inspect "$OLD" "$NEW" > /dev/null &&
     docker run --rm --user 0 --entrypoint bash -v "$OLD":/old:ro -v "$NEW":/new "$IMAGE" \
       -c 'find /new -mindepth 1 -delete && cp -a /old/. /new/'
   ```
3. `qits workspaces start 1000400`: a stopped container keeps its volume.

A volume that was on a lease comes back without Docker too: `qits workspaces placement-nodes clear`, recreate the
workspace, and set the placement nodes again once it runs. Its lease mounts the old volume. The target needs a free
WORKSPACE slot, and any other workspace that is made meanwhile goes to a lease as well.

## What an agent is told (qits-4749)

`internal/agents/message.go`. `agent_worktree.pending_text` is everything an agent has not heard yet
as far as the service knows. A message counts as heard only when the agent's session took it.

- **The id**: the front of the text that is being said is on the row (`said_id`, `said_text`), committed
  before the daemon hears of it. Every scheduler pass asks the daemon with the same id until it answers
  `TAKEN`; the daemon types a message again only when the session did not take it. Then that
  text is cut from `pending_text`, and what came meanwhile goes out under the next id.
- **Why it is held**: a daemon that did not type the message yet answers `HELD` and a reason, such as
  `DIALOG` or `WORKING`. The last one is on the row (`said_held_reason`) until the message is typed or
  taken, and an agent shows it as `messageHeldReason`.
- **A daemon from before 2026.1222.221838** knows no ids and types whatever it gets. There the agent's
  hooks tell: a `UserPromptSubmit`, or the `Stop` of a later turn. Without either, the message is
  typed again after a minute of idleness, three times in all. For an ad-hoc agent and for a harness
  other than Claude such a daemon's 200 counts as heard.
- **The ticket** says that the agent waits on `the platform's message of 18:37, not heard yet`, not on a
  person. With a dialog open it waits for a person.
- **The alarm**: after `QITS_WORKSPACES_AGENT_UNHEARD_AFTER` (5m, `0` turns it off) the agent gets the
  attention `MESSAGE_UNHEARD`, and one ERROR is logged per message.
- **An ad-hoc agent** raises no alarm: its person is there. Once its message was typed and not heard for as long,
  `waitingOn` names it in the same words, for the agents' list and page only (qits-5649). While the message is held,
  `messageHeldReason` says why instead.

### An open dialog (qits-5596)

While a harness shows a dialog, such as the question whether a command may run, the daemon types nothing. Its
`agentActivity` frames say so in the optional field `dialogSince`: since when the dialog is open, in epoch
milliseconds. It is on every frame while a dialog is open, a subagent's too, whatever the frame's state is, and on
none otherwise. When a dialog opens or ends the daemon sends its last frame again.

- A dialog that is open for 5 minutes gives the agent the attention `DIALOG_OPEN`, before `MESSAGE_UNHEARD` and also
  while its main conversation goes on. An ad-hoc agent gets none: its person is there. `AgentAttentionChanged` says it,
  and qits-projects tells the delivery desk.
- The attention goes with the first frame without the field. It stays while the daemon or this service is away.
- **A daemon that never sends the field** tells of a dialog only by a `Notification` that waits for input, and the next
  frame hides it. There the code does not come.

### A usage limit (qits-5716)

A harness that stops at a usage limit of its provider cannot go on until the reset. Claude Code then shows a menu, one
row of which spends money, so nothing is typed into it. While it waits, the `agentActivity` frames have
`"usageLimit":{"since":…,"resetsAt":…,"window":"WEEKLY"}` (epoch milliseconds; `resetsAt` and `window` may be missing),
whatever the frame's state is. A turn that ended with another error has `"stoppedOnError":true`: for an Antigravity
agent whose stored limit is used up, that is a usage limit too.

- The wait is on the agent's row (`usage_limit_*`) and shown as `waitsForQuota` on an agent and a worker; the field is
  missing for any other. The agent reads IDLE, and its item waits on `the reset of the weekly limit at 2026-12-27 20:00 UTC`.
- It hears no message, notice, goal or nudge until then: they stay in `pending_text`. It gets no attention for them.
- The status line may report the used-up limit only after such an error. So the last turn that ended with one is judged
  again in each pass, until the next turn, and nothing is typed for 90 seconds after it (`errorRest`): no message, goal
  or `/rename`. A used-up limit without a reset time counts too. This is in memory only: a daemon says its last frame again on a new connection.
- A daemon types by itself what it holds, so it is told of a limit that it does not know, once on each connection:
  `{"type":"agentUsageLimit","commandId":…,"usageLimit":{…}}`, with the `at` of the error's frame as `since`. An older daemon
  drops the frame.
- Claude Code goes on by itself after the reset, and a frame without the field ends the wait. If none comes for 5 minutes
  (1 minute for another harness; an hour after the stop when the reset is not known), the agent is started again on its session.
  Its first turn is what it has to hear, or `QuotaWakeText`. An agent with a person at its terminal, an ad-hoc or a
  refinement agent, is not started again.
- A limit that the frame names counts as 100 % used from then on.

## Usage limits of the providers (qits-5705)

The status line of an agent's harness is told how much of its provider's limits is used, and the `qits` CLI reports it:
`POST /workspaces/api/agents/me/quota`, with the agent's own token. Nothing here asks a provider, and nothing names the
account. `GET /workspaces/api/quotas` has the newest value of each limit, and for each harness the `group` of limits
its workers use; `GET /workspaces/api/quotas/history?harness=…&since=…` how they moved (`provider_quota_history`, a row
for each whole point, kept for 90 days).

An idle session repeats an old value for hours, so the time of a report says little. Which value stays (`nextQuota`,
`internal/agents/quota.go`):

- A report says how long ago its session first saw each value (`ageSeconds`; an age, as clocks of nodes differ). The one
  that was seen last stays, also a lower one of another session: a provider can give quota back within a window.
  `reportedAt` is then that time.
- Two values less than 5 seconds apart, and those of a CLI that says no age: a later reset is a new window, and within
  one window the higher value stays, unless the same session takes its own back.
- A stop at a limit counts as 100 % seen at that moment, so a value from before does not undo it.
- A value whose window is over changes nothing. An unknown window or group is left out.

## Workers (qits-5421)

A worker is an agent of the kind WORKER that the platform creates and ends. It is bound to no project and no work
item: it works on what is assigned to its id, in any project. This service creates none by itself: qits-projects' queue
or an admin asks for each. `QITS_WORKSPACES_WORKERS_ENABLED=false` lets none be created; the living ones go on and can be ended.

**The way back: end all workers first**, then turn it off, and only then roll back. A version before this one knows no
agent of the kind WORKER: it would neither drive nor end them, and their workspaces and items would stay.

In all else it is a standing agent (`isStanding`): a workspace of its own, unless several may share one, placed as the others are, its
session in `/workspace/base`, beside the filled checkouts of every project (its daemon makes a standing agent no
worktrees; `qits worktree take <item>` makes them from the checkout of the item's project), its Git refs from the items it holds, notices, and one goal for all its items. What
differs (`isWorker`, `internal/agents/workers.go`): its token is a dispatched agent's without a project claim; its
workspace is always filled from the mirror, also with the toggle off; `project.yml` neither declares nor retires it.
Until qits-5431 its workspace is one of the repository `qits-qits`.

- `POST /workspaces/api/workers` creates one. `prompt`, its first turn, is required. `harness` is
  what it runs, `CLAUDE` when left out (qits-5618); it keeps it for its life, also when the request is sent again with another. `requestKey` names the request:
  sent again with it, the request is answered with the worker it made, also an ended one. Refused with
  `NO_SPACE_AVAILABLE` when the nodes have no room beyond the workers whose container is not up yet, and with
  `WORKER_NOT_FILLED` when no placement node could fill its workspace: a worker without every project is of no use.
- `GET /workspaces/api/workers` lists them with their state and `openItems`, the open claims. A claim stays open at
  VERIFIED, so the exact number of open items is qits-projects'.
- `POST /workspaces/api/workers/{id}/end` (`reason`, `force`) ends one. `agents discard` on a worker is the same.

qits-projects decides when there is one more, when one ends, and who gets which item (qits-5422).

**Several workers in one workspace** (qits-5553, `internal/agents/shared_workers.go`). `workersPerWorkspace` on the create, 1
to 10, is how many may share one. Without it 1: each has its own. It is not stored, so a lower number ends nobody; a
full workspace just gets no further worker.

- **Who joins where:** the new worker joins the workspace of the oldest worker that has a free place, else it gets one of
  its own. Only that needs room. Nobody joins one that failed, that runs without its daemon or with one from before
  capability 15 (which pushes with one worker's token alone), or whose workers are all ending. The daemon of one that is
  not up yet is not known; it comes with the pinned image. The place is counted under a lock of the workspace and taken with the worker's row, so neither a request sent
  again nor a second instance puts more there than allowed. An ending worker keeps its place until it is ENDED.
- **Shared:** the base clones, the ports and the memory of one workspace. When its container is killed for memory, all
  of them are interrupted, started again on their sessions, and told of it. Their worktrees are one folder for each item.
  Token, Git refs, items, goals, messages and session are each agent's own. The daemon tries the token of each for
  an item's branch.
- **The end of one** leaves the others and the workspace. It is held only by what is its own: `worktrees/<item>/` and
  the branches of the items that it holds, or held last there, and any branch checked out in those worktrees. Its harness is stopped before its place is free; the files stay.
- **The last one** is checked for all of the workspace, also for what the others left, which then goes. Of two that end at
  once, also by force, the second is not removed after a check of its own part, but checked again. A worker that was never
  started there is not checked, so beside such ones alone a worker is checked as the last one.
- A workspace that failed before anybody worked in it, or is gone, is replaced by one for all of its workers. In one
  that failed and has the work of another worker, a new one waits, and its `startRefusal` says so.
- **The way back:** a version before this one discards a workspace with the first worker that ends. So set the number to
  1 and end the workers that share before a rollback.

The states are in the table `worker` (V0042): STARTED, WORKING once its harness ran, ENDING, ENDED. There is no way
back from ENDING, and an ended row stays. `tendWorkers` takes each one step on in every scheduler pass:

1. An ending worker gets no more goals, and one turn that has it push everything and write the state of each item on
   the item: its successor has nothing but the items. A harness that was started again since is told again. A STOPPED
   worker that holds items is started for it.
2. Once it is idle after that, its agent is discarded as any other is, after the check for work that never reached the
   git host, in its whole workspace. Leftover work keeps it: it is told once what there is, and `heldBecause` says it.
   So does an answer that is not of the whole workspace, which a daemon from before qits-5499 gives. The check runs
   beside the scheduler's pass, since a daemon may take 30 s for it.
3. `AgentRemoved` (DISCARDED) has qits-projects take its open items back. It is kept in the row with the removal and
   published again until it is out (it may come twice). `detail` says how it ended and the reason of whoever asked,
   `discardedBy` who that was. Only then its workspace is discarded, unless others go on there, which
   `WorkspaceRemoved` (NO_AGENT_LEFT) tells, and the worker is ENDED.

A worker that never ran, or whose workspace is gone, ends without 1 and 2; `leftOver` says of the second that it is not
known what it left. One whose harness runs but never began a turn, as one of Antigravity that is not signed in
(qits-5626), ends without 1. A message that still waits for a worker when it ends is dropped: the log says so, with the
worker and the message's length. Its sender is not told, as no row names one. One that does not answer is ended with `force`. Its own harness is stopped first, since a daemon does not
look at the base clones for a busy one; then `leftOver` says what it left, or why that is not known, and how long its
directory stays: its worktrees are not touched, and in a filled directory they stay on the node for a week. All that is asked of the
daemon has 20 s, and then the agent goes anyway. It can be 40 s when the last two of one workspace end at once, so a caller has to
wait longer (qits-projects: 45 s). The orderly end stops nothing: it waits until the worker is idle.

A harness or container that crashes is started again on its session: a harness at once, and when it dies again within
`QITS_WORKSPACES_AGENT_UNASKED_EXIT_REQUEUE_WINDOW` after a pause of 1 minute, then 2, 4 and so on up to 30; `startRefusal` says
so. And a restart of this service goes on from the
rows. A workspace that failed before the worker ran there is discarded for another. A lost node ends nothing: end the
worker by force.

## Ad-hoc agents (qits-4755)

A person runs a workspace container on their own machine and leads its agents from a terminal, with
the `qits` CLI. `/workspaces/api/adhoc/agents` creates, lists, starts, stops and removes these agents
(`docs/openapi.yml`). Only a person's own CLI sign-in may call it (`credential_type` `cli`, not
delegated, not an agent's, not `qits:system`) or an admin agent, and only for the agents they lead: the leader is the
token's subject. Stop and remove also take the leader's own browser session (qits-5586): the landing app
offers them. So does a removal that the agent prepares. Everyone else sees such an agent in the usual lists (`adhoc`, `leader`, `host`), and
the other verbs refuse it (409 `ADHOC_AGENT`, `ADHOC_WORKSPACE`). A renewal
of its token stops the agent; its next start has the new one. Only the leader and `qits:system` may
prompt it or, beside the agent itself, change its waits (403 `ADHOC_NOT_LEADER`, `internal/leader`): what it is told, it does on the leader's machine.
An admin agent has here what another person with `qits:admin` has (qits-5558): it sees these agents, and every
verb on them is their leader's, but for those in its own workspace, see below.

- **The first turn** of a new agent has it read `qits help guide`. `QITS_GUIDE_VARIANT=adhoc` in its
  environment picks the guide that sends it to no work by itself. It works on what it is asked to, on
  the items assigned to it and on the item it was started for.
- **The lease** (qits-5350) is kept by this service, in `adhoc_lease` (`internal/lifecycle/adhocleases.go`),
  with the leader as its holder; qits-system has no part in it. The CLI claims it at
  `POST /workspaces/api/adhoc/leases/{leaseId}/claim`, starts the container and reports it at `/report`,
  and each change is applied to the workspace at once. This service ends an EXITED or FAILED one itself.
  Without a report for `QITS_WORKSPACES_ADHOC_REPORT_GRACE` it ends; a restart of this service, or an
  outage of its database, gives it the full time again. Its spec has secrets and is deleted with its end,
  the row 7 days later, but for the claimed leases of a workspace that is ACTIVE or that its leader removed. A workspace that names a lease not kept here is taken as stopped. A stopped
  workspace keeps its files on the leader's machine; the next start asks for a new lease with new tokens.
- **A removal that the agent prepares** (qits-5852, `internal/agents/adhoc_resolve.go`). A removal is refused while work
  would be lost. `POST …/{id}/removal` has the agent resolve it instead: it is told once what the check found, and to push
  or discard it. When it has ended that turn and nothing is left, the next pass removes it as a removal without force does.
  With nothing left it is removed at once. The request is on the agent's row (`removal_*`, V0056), so it outlives the
  terminal and a restart of this service. The agent's answer has it as `removal`, and `removal.keptBecause` says why the
  agent stayed: work was still left, it was stopped, a usage limit holds it, it did not take the message for
  `QITS_WORKSPACES_AGENT_UNHEARD_AFTER` (a dialog, text in its input line, or blocked notifications), or for 10 minutes its daemon did not
  answer, a question of it was open, its background work did not end, or no end of its turn was reported. In doubt it stays. Then the request is over. One that is stopped or waits for a usage limit is refused (409
  `ADHOC_CANNOT_RESOLVE`). `DELETE …/{id}/removal`, or a message of its leader through this service, calls it off; one of an admin agent does not. So does a
  start, and a work item that it gets meanwhile. The instance that removes the agent claims it on the row first (`removal_claimed_at`): from then on
  all of these are refused (409 `AGENT_REMOVED`), and one that came before ends the removal, also with two instances.
  A claim is given back only when the daemon refuses. Without its answer, or after a crash, the checkout may be gone: the daemon is asked again,
  one that knows no such agent has removed it, and after 10 minutes the agent stays because it is not known. Whether its turn ended is told by when
  this service received the frames, not by the clock of the agent's machine. What the leader types
  into the agent's terminal is not known here from what the platform or a background task prompts, so the CLI calls it off then.
- **The files of a removed workspace** (qits-5784) are deleted by the leader's CLI, and only when this service says
  that the leader removed the workspace: `POST /workspaces/api/adhoc/leases/removed`, by `workspace.removed_by_leader_at`,
  which only a removal of the last agent by its leader sets. The sweep of an empty workspace and the end of a deleted
  leader's do not. An older service answers 404, and the CLI deletes nothing.
- **The work items of a removed agent** need nothing here or in the CLI: qits-projects hears its `AgentRemoved`
  (`DISCARDED`) and unassigns those that it still holds by its id and that are not VERIFIED, DONE or DROPPED. The outbox
  and the listener try again. Were the event lost, the items would show as orphaned. A stopped agent keeps its items.
- **An old CLI**: create, start and replace refuse a `qits` older than 2026.1226.21308, which would claim
  at qits-system (426 `CLI_TOO_OLD`), by its `User-Agent: qits/<version>`; the older ones send none of
  their own. A build from source (`qits/dev`) counts as new. List, stop and remove work with any CLI.
- **A stop names its run** (qits-5470): `POST …/{id}/stop?command=<commandId>` stops the agent only while it
  runs with that command. When it was started again meanwhile, the answer is 409 `ADHOC_OTHER_RUN` and nothing
  is stopped; when it does not run, 200. An older CLI sends no `command`, and stops whatever runs.
- **Secrets**: the container gets its workspace's own `QITS_WORKSPACE_DAEMON_API_TOKEN`
  (`workspace.daemon_api_token`), never the service's, and no MCP server credential.
- **An admin agent** (qits-5065, `"admin": true` at the create) has a token of kind `workspace-admin`,
  so it also holds `qits:admin-agent`. Only a person with `qits:admin`, or an admin agent, may ask, and
  its leader needs the role again at each start, replace and prompt (403 `ADHOC_ADMIN_ONLY`). `agent_worktree.admin_agent` is set at the insert and never again, and every
  token of the agent follows it. It shares a workspace with normal agents (qits-5390), and agents of one
  workspace can read each other's token: whoever runs beside an admin agent can use its role.
  `workspace.admin_agents` only says that the first agent was an admin agent. It has nothing to do with Docker, which only the CLI gives and knows of.
- **An admin agent uses ad-hoc agents too** (qits-5614): it creates, lists, reads, starts, stops, removes and prompts
  those in the workspace it runs in itself, admin agents included. Its token has the
  kind and the role of one, and the token's subject finds the agent (`Service.AdhocAdminAgent`), never the claim
  `agent_id`. It acts for the person who leads the workspace. It asks for no lease:
  the harness starts in the container that runs (409 `ADHOC_WORKSPACE_STOPPED` when none does). Another workspace is
  refused (403 `ADHOC_OTHER_WORKSPACE`), the same person's too, and so is itself (409 `ADHOC_ITSELF`), so it never removes
  a workspace. It adds no agent to 10 live ones (409 `ADHOC_WORKSPACE_FULL`). `replace` and the lease calls stay a person's.
- **Who started it** (`agent_worktree.started_by`, `startedBy` in the API) is `agent:<id>` or the person's subject,
  written with the insert. It is a record, and nothing is decided by it.
- **Its leader** (qits-5568) is named to qits-idp in each commission of its token (`userId`), when
  `workspace.leader` is a user id; any other value is left out, and the token names nobody. A leader who was
  deleted gets no agent and no token (409 `ADHOC_LEADER_GONE`). The listener
  `qits-workspaces-goservice.DeletedLeaders` (`internal/agents/leader_gone.go`) hears qits-idp's `UserDeleted`,
  from the beginning of the log, and removes that person's agents (`AgentRemoved`, `DISCARDED`) and their
  workspaces. The files on their machine and the pushed branches stay. It logs one INFO line per event with
  the number of agents, also 0.
- **The scheduler** never puts another agent there, never starts, moves, restarts or nudges
  one of these agents, and removes one only when its leader asked for that. A turn for a stopped agent waits until its leader starts it. The workspace
  stops with its last running agent and is removed with its last agent.
- **An agent** has the branch `external/<name>`, and its name is unique in the project. Work items
  assigned to it are its claims, as for a standing agent: they give it Git refs and notices. An item
  is its by the agent's id (qits-5034): a user or a later agent of the same name does not hold it, and
  a new token changes nothing. The name decides only for an assignee without an id, and only in the
  item's own project.
- **Items of other projects** (qits-5428). A standing or an ad-hoc agent may hold an item of any project.
  Its claim, its Git refs (`ticket/<id>`, `epic/<id>`), its notices and its waits are those of an item of
  its own project. The items come from `GET /projects/api/work?assigneeId=<agent id>`. An answer that fails,
  is not whole or is too large (WARN) releases no claim. An `@name` reaches the agents of that name in the
  item's project and those elsewhere that hold the item or its root; when the project has none, the one
  agent that has the name in all projects. The agent's own worktree and its token stay those of its project.
- **Further items of a dispatched agent** (qits-5430, `internal/agents/held_items.go`). An agent dispatched on
  one item may be assigned others, of any project. Each of those is a claim, by the agent's id alone, with the
  Git refs and the notices of a standing agent's; the token in use gets the refs at once, and each new token
  has them. Its own item is never a claim: its refs are those of the dispatch, no claim takes them away, and
  qits-projects tells the agent of comments on it. The standing pass finds what an event missed. An answer
  that fails, of qits-projects or of qits-idp, takes no refs away.
- **Worktrees in other projects** (qits-5430, qits-5735). Each start names in `projects` the other projects of the items
  the agent holds, its own item included. An item of a further project that comes while the agent is up is
  told by `PUT agent-worktrees/{agentId}/projects`, off the event's path: a failure is logged, and the next
  item or start asks again. Both answers may carry `missing` entries (`projectSlug`, `code`, `reason`):
  - Permanent misses are kept for the daemon's current connection and cleared when it connects anew: `NO_OTHER_PROJECTS`
    (unfilled workspace) logs once at INFO and stops asking the daemon for any other project; `NO_CHECKOUT`,
    `ORIGIN_NOT_AT_GIT_HOST` and `INVALID_SLUG` log once per project at WARN and skip only that project on later calls
    and starts; `STANDING_AGENT` is ignored without repeating warnings.
  - Transient misses (`MAKING`, `FAILED`) log WARN with the daemon's code and reason and are retried on later items and
    starts. Older daemons that omit `missing` keep the fallback WARN and retry behavior; a daemon that does not know the
    call (404, 405) is not asked again until it connects anew.
  No worktree is removed. A project's own agents (the desk, a refinement session) get none, and
  neither do the standing agents and the workers, which make theirs with `qits worktree take`: their daemon is not asked.
- **Where a refinement session starts** (qits-5430). The start of one whose item is of another project than the
  workspace's names that project's slug in `project`, and the daemon starts it in the checkout of that project,
  with the session it had. No other agent's start has the field, and a daemon that does not know it starts the
  session in the workspace's own checkout, as before.
- **A Claude agent of a project that was stopped in the middle of a turn** (qits-5925, `internal/agents/turn_open.go`), such as the
  desk, gets `ResumeText` with its resumed session, unless a message waits for it: its surface has no first prompt, which gets
  the others going again. `agent_worktree.turn_open` says whether it was in a turn. Hooks write it; the end of a harness does not, and a launch
  sets it to false. A refinement session gets nothing.
- **Antigravity without a person** (qits-5626, `internal/agents/agy.go`) sends its first hook with its first turn, so:
  - A session that is resumed with nothing to hear gets a short text. Without a turn its daemon could type nothing.
    The text also fits a new session, which the daemon begins when the old one's files are gone.
  - A sign-in that fails shows only in the terminal. An agent whose present harness sends no hook within 3 minutes of its start gets a
    `startRefusal` that says so, until a hook comes. A worker is STARTED, not WORKING, until its first hook, so
    qits-projects tells the desk of it as of any worker that has not run.
  - At its first start on a node it asks for the colours and for its terms, where nobody answers. So a daemon refuses such a start, and
    `startRefusal` names the terms and the node; the scheduler tries again. The owner answers once per node, in an ad-hoc agent
    with Antigravity there. Or they accept the terms for every node with the toggle `workspaces-agy-terms-accepted`
    (`internal/lifecycle/agytermstoggle.go`, default off): each start then says `agyTermsAccepted`, and the daemon writes the answer.
    Only the owner switches it on; it is a setting and stays. The **data use** is not in it: Antigravity keeps that in the Google
    account, and the owner sets it there once (`/settings` in Antigravity, `Enable Telemetry`).
    Switching the toggle off later takes nothing back on the nodes that already have the answer: Antigravity goes on without asking there.

    ```bash
    qits toggles show workspaces-agy-terms-accepted -o json | jq .version     # the version to send
    echo '{"version":0,"rules":[{"kind":"STATIC","value":true}]}' | qits toggles set-rules workspaces-agy-terms-accepted
    ```

  - A daemon that connects again also repeats the last word of a harness that crashed, in any order with the present
    one's. Of any agent, the older command's word does not count (`activity.isOutdated`).
- **The display name** (qits-5788) of an ad-hoc agent is `Ad hoc <n>`, or its name when a person gave it. The number
  (`agent_worktree.adhoc_number`) is the lowest that no ACTIVE agent has, in any project. A stopped agent keeps it, a
  removed one frees it. The API answers it as `displayName`; the name stays the identifier everywhere. A removed
  agent is answered with its name in place of the number, also in its `sessionName`; its row keeps both.
- **The session name** (qits-5063) of its Claude session shows its assigned work, the counter first (qits-5785):
  `<done>/<all> <display name>`, or with the item (`1/2 qits-12 Fix the login`) when only one is not done, and the
  display name alone without any. VERIFIED counts as done. With all done the item stays
  (`agent_worktree.session_name`). The API answers the name as `sessionName` of the agent. The daemon gets it with the start and, on a change or a
  new connection, from `POST agent-worktrees/{agentId}/session-name` (`internal/agents/session_name.go`).
  A worker's is `<done>/<all> <worker>`, as `1/12 worker-5`, also with one item left, and `worker-5` without
  any (qits-5619). A daemon from before qits-5619 refuses it, and the session keeps the name it has.
  A refinement session is named for its work item by its daemon, as an item's own agent is (qits-4854,
  `internal/agents/room_name.go`): the start reads the item, and `POST /agent-dispatches/entity` passes
  its new facts on. The row keeps none of them, so the item stays no item of the agent's.
- **The statement of a project's agents** (`PUT /projects/{projectId}/agents`, qits-4851,
  `internal/agents/project_wanted.go`) is the whole list: an agent it leaves out is removed, and an empty
  one stops the workspace. The refinement sessions of every project run in one workspace (qits-5404), so a
  session's item may be of any project. Its row names the workspace's project, and its token's claim
  `project` the item's, by the slug in the qualified id (`Service.tokenProject`); while that project cannot
  be told no token is minted, and the next start tries again. A token without that claim does not wait for it.
  A token that is held stays.
- **A new conversation** (qits-5513, `internal/agents/new_session.go`). With `endSession` (`sessionId`, `askedAt`) the
  statement asks to end that session of an agent; it is stated again until it is done, and left out it is withdrawn.
  - *The same agent goes on without a session*: its row, id, token, waits, memory, volume and what it still has to hear
    (`pending_text`) stay, and so does the transcript of the ended session. The start says `newSession: true`, so
    the daemon falls back to no session it remembers. From then on the new session is resumed as any other.
  - *When*: the scheduler, between `renewProjects` and the starts. The agent runs, has no turn, no background work however
    long that runs, no open dialog and nothing to hear, and has been idle for 5 minutes. From 3 hours after `askedAt` on
    the first idle moment will do. Then the daemon looks last (`POST agent-worktrees/{agentId}/yield-idle`): it alone sees
    a half-typed prompt, and it stops the harness in the same step or changes nothing.
  - *What it waits for* is `endSessionWaitsFor` in the answer; null when nothing is asked for, or it is done. Only the
    process that holds the daemon's connection acts; another one answers `DAEMON_UNREACHABLE`. While the harness
    is stopped `commandId` is null.
  - *After a crash* before the row is written the session is resumed, and the request still stands.
  - *The ended session does not come back* (`agent_worktree.ended_session_id`): a late frame of it is ignored, a start that
    answers it is not recorded, the harness is stopped again before the new session begins, and a new agent does not
    resume it. So `/resume` of it in the agent's terminal is not recorded either.
- **On a chosen harness, and by force** (qits-5859, the same file, `internal/agents/agy.go`). Each of them begins an empty conversation.
  - *`harness` of the statement* (`CLAUDE` or `AGY`) is kept as `agent_worktree.next_harness` and changes nothing by itself. It is
    taken when a session ends, however that was asked for; left out, the agent keeps its harness. Only a new row that resumes
    a session gets that session's harness.
  - *`force` in `endSession`* cuts off whatever runs: the turn, background work, a dialog, a half-typed prompt. A usage limit ends too.
    It waits only for a daemon that does not answer, and while the workspace's container is replaced. Without a running container
    there is nothing to stop, and the end is written at once.
  - *An agent without a session*, such as an Antigravity one before its first turn, is started anew by force too; `sessionId` is then left out.
    Each `askedAt` is done once (`ended_session_asked_at`), so a request that is stated again restarts nothing.
  - *The first turn on Antigravity* is a short text: read the guide and the notes, open no dialog. What the agent has to hear
    comes after it. Its notes are the ones of Claude Code, which Antigravity does not load:
    `/claude-home/.claude/projects/-workspace-base-<slug>/memory`. After a restart of the container it gets `ResumeText`, as a worker does.
  - *It does not run*: `startRefusal` says why. A start that has been refused for 3 minutes, or no turn 3 minutes after a start, also logs one ERROR.
    The desk's names the commands that bring it back to Claude Code. An issue shows only the first 200 characters of the line, and nothing that is in quotation marks.
    Nothing goes back to Claude Code by itself.
  - *Before a rollback* to a version from before qits-5859 the agent has to be on Claude Code: that version gives a resumed Antigravity
    session of a project's agent no turn, so it hears nothing.
- **A token renewal waits for the end of the turn** (qits-5534, `internal/agents/renew_noted.go`). `POST /agents/{id}/renew-token` of
  an agent whose harness runs is noted on its row (`agent_worktree.token_renewal_*`), and answers `renewed: false` while the agent
  works. One that is at rest is renewed within the call.
  - *When*: by the wait of a new conversation, without its 5 minutes: a pass finds nothing in the way, and the daemon looks last
    and stops the harness in the same step (`yield-idle`). Then the token is minted and stored, the old one revoked, and the same
    pass starts the agent again on its session, with what it still has to hear. The stop comes first, as qits-idp rotates some tokens
    in place. There is no longest wait: `tokenRenewal` of the agent says what it waits for, `force` renews at once and cuts the turn
    off, and `DELETE /agents/{id}/renew-token` takes the request back.
  - *Messages*: a new one is held for 15 s after the end of a turn at most while a renewal is noted, or it would begin the next
    turn first. It stays in `pending_text`.
  - *Failure*: the agent goes on with its old token, and the next try comes after 1, 2, 4 ... at most 30 minutes, at a moment of rest.
    The third failure in a row logs one ERROR.
  - *It is over* with every change of the token, whoever makes it (`UpdateAgent`, `UpdateProjectAgent`). An agent that is stopped
    meanwhile is renewed without being started. An ad-hoc agent's is never noted, since it would end its leader's terminal:
    409 `AGENT_BUSY` while it works.
- **One bad entry of a statement is skipped alone** (qits-5404), with a WARN that names the agent and the
  reason: a wrong name, state, surface or token, the later of two of one name, an item that is not there or
  cannot be looked up, a write that is refused. A known agent of the name is left as it is, also when every
  entry was skipped. Only what is wrong with the statement itself (`projectSlug`, the repository) refuses
  it, and an outage of the database is an error.
- **An item that moves away** (qits-5035) gives its previous holder a turn, once: `(<who> has assigned
  <item> to <holder>: stop working on it, and say on the item what you have not pushed)`, or `(<who> has
  unassigned <item> from you: …)`. That goes for standing and ad-hoc agents and for the agent that was
  dispatched for the item (`internal/agents/taken_over.go`). No turn for the agent's own change, for an
  item that is VERIFIED or closed, for a removed agent, and when the agent holds the item again by now.
  A STOPPED agent hears it at its next start; a dispatched agent whose workspace is stopped is not told,
  since a turn would start that workspace. The nudge to carry on does not go to a dispatched agent whose
  item another user or agent holds by id.
- **The daemon** is on a machine the platform does not control. It is believed only about the agents
  of its own workspace, and the proxies open it only for its leader, `qits:system` and its own agents.
- **Its version** (qits-4990) is the tag of the workspace image the lease was given, and a running
  container is never replaced by itself. Every answer's `workspace` says `daemonVersion` (the
  connected daemon's hello), `imageVersion` (the tag a new lease gets now) and `daemonOutdated`.
  `POST …/adhoc/agents/{id}/replace` ends the lease and begins a new one on the current image; every
  running agent stays RUNNING, and the new daemon starts each again on its session with what it still
  had to hear. It refuses 409 `ADHOC_DAEMON_CURRENT` (not outdated, or no daemon), `ADHOC_AGENT_BUSY`
  (an agent is not IDLE, or a message to it is on its way) and `ADHOC_STILL_STOPPING` (asked again, it
  goes on). With `?force=true` (qits-5151) a busy agent is no refusal: its turn is cut off, and a line
  after its other messages tells it to go on once it runs again. The scheduler leaves the agents alone until the new daemon connects, 30 minutes at most
  (`internal/agents/replace.go`).

## Branches, reads and event streams

qits-3347. Each package serves its routes; `main` wires them (`reads.go`).

- **Branches** (`internal/branches`): merge, cleanup, the release's resolution of a branch and the
  sweep, through the service's own git mirrors (`internal/gitmirror`). A workspace has no branch
  since qits-1152, so every branch is a plain branch: the one thing that protects it is an ACTIVE
  agent whose wrapper branch it is. Merging into the default branch is 409 `RELEASE_REQUIRED`. A
  branch is deleted only when nothing on it is missing from the main branch, and never a `rel/`
  branch: release fold branches belong to qits-release, which deletes them when their request ends
  (the sweep skips them whatever `keepPrefixes` says, cleanup answers 400; qits-4245). The delete names the
  commit that was checked, so a branch that moved since stays. The sweep requires `dryRun`: without it, 400
  (qits-4381). The resolution marks the agents of a
  closed item OBSOLETE and publishes `AgentObsolete`. An agent of a VERIFIED or DONE item that is in a
  turn or has a message to hear stays ACTIVE; the first scheduler pass after that marks it, at the
  latest 24 h after its last sign (`stillWorks`, qits-4820). An agent dispatched on one item that holds another,
  assigned to it and not VERIFIED, DONE or DROPPED, is not ended for the first one's sake, with no time limit: not
  OBSOLETE, not stopped, not removed, and ACTIVE again when it was OBSOLETE. qits-projects is asked for its items
  (`heldItemsOf`, qits-5577); while that does not answer, nothing is ended. An answer that keeps an agent counts for
  a minute, one that ends it is always fresh.
- **Reads** (`internal/readapi`): the history (list, get, PATCH preamble and result), the workspaces
  of work items (from the agents, as Java's live path), and the launch pins.
- **The live stream** (`GET /workspaces/api/live`, qits-5603, `internal/feed`): `{"kind":"agents","ids":[…]}`, at
  most once a second, names the agents of which something changed: started, stopped, busy, a wait opened or
  closed, and so on. An open page reads those agents again. It has the roles of `listAgents`. Whatever publishes an
  event about an agent tells it first, also when no event goes out. It keeps nothing and tells only the pages of
  its own process; what a part or a person acts on later stays an event.
- **Capture** (`internal/capture`): a running app posts a page snapshot (JSON or gzip, at most 10
  MiB inflated); the service files an IMPROVEMENT ticket in qits-projects with it. `OPTIONS` and
  every answer on the capture path carry `Access-Control-Allow-Origin: *`; no other path does.
- **Event streams** (`internal/events`): server-sent events. A hint carries no data, only its topic
  (`git-status`, `process`, `agents`, `agent-activity`, …), debounced per channel and topic to the
  first and at most one more per second. A `ping` every 25s. A browser that reads too slowly is
  dropped (32 hints buffered, 15s per write); EventSource reconnects. At most 1024 streams at once.
  Producers call the `events.Hub` in `app.Deps.Hints`: the lifecycle (runtime changes, technical
  processes), the daemons' `WorkspaceChanged` nudges, and the agent machinery (qits-3344:
  `AgentsChanged`, `AgentActivityChanged`). A technical process streams its frames as JSON, then
  `done`, then ends.
- **The desk binding** (`desk.MayUse`): a caller with `qits:desk` or `qits:desk-admin` and none of
  admin, admin-agent and system reads and changes only what belongs to a repository the registry
  places in its token's `project`, checked on the row or repository actually used. A registry that
  does not answer, or a repository it does not know, is 403. This covers the history, the work-item
  lists (filtered), the workspace and process streams, capture, the resolution and the sweep. The
  sweep takes a desk's repository names and main branches from the registry, and allows it a dry
  run only. **The platform's delivery desk** (`desk.IsPlatform`, qits-5058), a token with `qits:desk`
  that names the project with the slug `qits`, or that has no `project` claim and the `context_kind`
  `desk-delivery` (qits-5426), is bound to no project, here and in every desk binding
  below: it serves every project. A binding compares slugs: the one of the token's project is read
  from qits-projects and kept, and while it cannot be read the caller is refused. Its own waits
  (`/desks/{projectId}/waits`) are those of the project its token names; without the claim they are those
  of the project `qits` (`desk.HoldsPlatformWaits`, qits-5427), so they stay the same when its token loses
  the claim. A `desk-session` token without the claim has them too, if it holds `qits:desk-admin`. The
  slug of a project named by its UUID comes from the service's own rows, else from qits-projects; without either
  it is 503.
  Java binds fewer of these (reads, the sweep's dry run, unknown repositories).

## Prompts and transcripts

qits-3345: `internal/prompts` (drafts and images), `internal/transcripthost` (the store, the
ingest, usage and the session restore) and `internal/sessionapi` (the 14 routes).

- **A draft** is opaque JSON the compose UI owns. A save is refused 413 when its content and
  serialized prompt pass the limit, and 400 when the content is not one JSON document, before the
  database is asked. An agent that is unknown or removed is 404.
- **An image** is kept only when its bytes are a PNG or a JPEG; the type stored is the sniffed one,
  never the caller's. 413 over the limit. The base64 is read as Java reads it: padding optional, no
  line breaks. A label is at most 255 characters (400). The list streams one image at a time; the
  content answers `nosniff` and `no-cache`.
- **The desk binding**: a caller with `qits:desk` or `qits:desk-admin` and none of admin,
  admin-agent and system writes only for an agent of its token's `project` (403). Every reader
  reads any agent's draft and images.
- **Who reads sessions and transcripts** (qits-4739): admin, admin-agent and system those of every
  project, and so does an agent whose token names no project (`desk.AgentWithoutProject`, qits-5427):
  `qits:agent`, no desk role, and a `context_kind` of `workspace`, `workspace-admin`, `project-agent`,
  `named-agent`, `refinement` or `desk-session`. Everybody else, an agent and the desk, reads only those
  of its token's `project`, else 403. An
  agent's project is that of its item for a refinement session (qits-5404), else the one its row names
  (`project_slug`), else its repository's. Any other token without a
  project (but the platform's desk's), or a project that cannot be looked up, is 403 too. The history's routes check the
  workspace's repository, then leave out an agent of another project; of another project's workspace they
  show a caller the refinement sessions of its own project's items. The platform's delivery desk
  reads those of every project (qits-5058).
- **The transcript store** is on the service's volume: `<root>/<agentId>/<sessionId>.jsonl` and
  `<root>/<agentId>/<sessionId>/subagents/agent-<id>.jsonl`. A daemon's `TranscriptChunk` is
  written only for an agent of the workspace whose socket it came on, only when its offset is the
  size held (else a `TranscriptResync`), and only at an address in the grammar. No link is
  followed. Writes run on one goroutine in arrival order, behind a bounded queue.
- **A daemon asks for the size held before it sends** (qits-5659), with an empty chunk at the offset 2^63-1: it is
  answered as every chunk at a wrong offset. `testdata/transcript-host.json` states the answers and is the same file
  in qits-workspace-godaemon: change it, and what it states, only in both.
- **Platform tokens are masked** (qits-4720, `internal/redact`): every `qits_tok_` token in a chunk
  is stored as `qits_tok_` and 43 `*`, the same length, so the daemon's offsets still hold; one the
  daemon cut across two chunks is masked on both sides by `Append`. What was stored before is
  masked in place once, in the background at start-up (`Store.RedactHeld`); the marker
  `<root>/.qits-4720-redacted` makes later starts skip it. Only counts are logged.
- **Usage** (qits-5566): each assistant message, and each Antigravity step with token counts, is claimed once in
  `transcript_usage_message` and, in the same transaction, added to its agent's sum for its model in `agent_usage`.
  `GET /agents/{id}/usage` reads the sums, for whoever may read the agent's sessions; they stay when the agent is
  removed. They start with the first message counted after V0043 (`countedSince`). No event tells them.
  A save or an image change fires `prompt-draft` or `prompt-attachments` on the event streams' hub.
- **Sessions** list what the store holds; a session id is matched against the listing, never used
  as a path. A line over 32 MiB is skipped. The store keeps an Antigravity transcript as shipped;
  the listing and the transcript read its steps as the Claude envelopes a live session shows (qits-5300).
- **The list reads no transcript whole** (qits-5544, `numbers.go`). The span, the turns and the subagents an
  Antigravity call started are counted once, up to an offset, and kept beside the transcript: `.<sessionId>.numbers`,
  `subagents/.agent-<id>.numbers`. Everybody counts on from there: the ingest once 64 KiB are new, a list what is
  left, at most 32 MiB in one request. The file is replaced in one step, never by numbers that go less far, and has a
  hash of itself and one of the first and the last 512 bytes before its offset. When one does not fit (damaged,
  another layout, a shorter or another transcript), the transcript is counted anew; deleting the file is harmless. A
  version that does not know these files ignores them, and what it appends is counted later.
- **At each start `Store.CountHeld` counts what is left**, in the background, one transcript after the other, the
  last changed first, at 16 MiB a second. The first time that is the whole store. A session it has not reached is
  listed with its right id and span, and with the `messageCount` of what was counted so far. It also removes the
  numbers of a transcript that is gone.
- **The last answer** is read backwards from the end to the last prompt (`Archive.LastAnswer`). An answer whose
  texts take more than 64 MiB of transcript or 1 MiB of text has only the newest, below
  `[Older parts of this answer are left out.]`. Every read stops when its request ends.
- **A transcript is read in parts, newest first** (qits-5529, `Archive.Part`), because a long session has
  gigabytes. `limit` (lines, 200) and `bytes` (256 KiB, at most 3 MiB) bound a part, and `older` of its
  answer is the `before` of the next one. It is the offset of the part's first line, which stays: a
  transcript only grows. The file is read backwards from there, so neither memory nor time depends on the
  session's length. A line that does not fit in `bytes` on its own is a `qits_line_cut` line; a last line
  without its newline counts once it is valid JSON. A subagent's transcript is read on its own, with
  `subagent`. An Antigravity result names no call, so the 8 MiB before a part are read for the calls
  that wait; the marker of a subagent comes from the numbers. A call with none of the
  parameters is an older client's: it gets the newest part too, below a `result` line that says so,
  which an old `qits agents transcript` prints.
- **Restore** (`transcripthost.Restore`, `DaemonUpload`): puts a held session back on a daemon
  through `POST agent-worktrees/<agent>/session-files`. The agent start (qits-3344) calls it.
- **The memory files** (qits-5408, `internal/projectmemory`): the Claude Code memory of a project's agents,
  `.claude/projects/<folder>/memory/<file>.md` on the project's sessions volume, of which each node has its
  own. `project_memory_file` holds them per project, `project_memory_version` the last 5 contents of each
  that lost a conflict or were deleted, and `project_memory_seen` what each volume had after its last
  sync, which tells a deleted file from one that never was there. The volume has an id of its own, so a new
  or emptied one deletes nothing. The sync goes both ways (`decide` is its table): of two edits the later
  one wins, and `MEMORY.md` also gets the other's lines that link to a file still held. It runs before each start of
  an agent, for 30 s at most, after which the agent starts anyway with a WARN; and when the daemon says that
  the files changed (`workspaceChanged`, topic `memory`, which the event streams leave out); and, for 10 s
  at most, before a container is stopped, deleted or released on purpose (`lifecycle.Service.BeforeEnd`). One sync
  of a project runs at a time, over all replicas. The project is that of the workspace's repository. In a
  workspace that shares the session volume of `qits` only the project's own folder is synced, `-workspace-base-<slug>`. A
  workspace without a project, and an ad-hoc one, is never synced, since its `.claude/projects` may hold other projects' files. Platform tokens are masked
  before hashing and storing. A daemon from before the doors (`memory-files`, 404) is skipped,
  and a file with a NUL byte is left alone. No route reads the files,
  and the container proxy refuses the doors to everybody (403).

## How long the events are kept (qits-5391)

Each published event declares it (`internal/eventkeep`, which every publisher goes through): 30 days.

An event says that something happened that another part or a person acts on. Progress, measurements and
settings are none: they are read from the service that has them (qits-5566).

## Waits (qits-3346)

An agent, a project's desk or a project's long-running agent says which event it waits on. The
service tells it when the event arrives, when the subject can no longer get there (BROKEN), or when
the wait times out. A wait with no selection is a timer. Every wait ends: one with no timeout gets
the platform's ceiling. The one exception is a review thread's wait, which the platform declares
with no expiry (see "Review threads").

The 9 APIs, each a create (`POST`), a list (`GET`, `?state=`) and a cancel (`DELETE .../{waitId}`):

- `/workspaces/api/agents/{agentId}/waits`: the agent itself (its credential's subject), a person
  (`qits:admin`), an admin agent (`qits:admin-agent`, qits-5558), the platform (`qits:system`), or a desk that serves the agent's project. At most 8
  open waits per agent; only an ACTIVE agent waits. A wait may name an item of the agent's project,
  of any archetype (`work`, qits-5106): answers, lists (`?work=`) and turns show it. Without one it is
  the item the wait is on, or the one its branch names (ticket/<id>, epic/<id>), also for the wait
  that a branch's join declares (qits-5109). If that item is unknown, of another project, or not
  answered within 2 seconds, the wait has none; an item that `work` names is refused then. It
  changes nothing about the item: qits-projects does not show the item as waiting, and a dropped
  item ends no such wait.
- `/workspaces/api/desks/{projectId}/waits`: the desk of that project (`qits:desk-admin` with that
  `project` claim, or without the claim for the project `qits`), a person, an admin agent or the platform. At most 8 open waits per desk. `work` is refused (400).
- `/workspaces/api/project-agent/waits`: a project's long-running agent only (`qits:agent`,
  `context_kind` project-agent, a project uuid). Each wait names its work item (`work`, an epic or a
  ticket of that project). Without the claim `project` (qits-5427) the caller is the active standing agent
  whose credential it is, its waits are stored for the project of its row, and the item may be of any
  project, also in the agent's own API above. At most 8 open waits per agent and item. Cancel answers 204.

Every view of a wait names the project of its subject, `subjectProjectSlug` (qits-5418): another than
the holder's when the wait is on something of another project. The subject's lookup writes it
(`applyResolution`), so it is null until the first one, for `OTHER` and `TIMER`, and for a branch of
several projects that the wait narrows to none.

`/workspaces/api/waits` (qits-4517) is these APIs as one, for the `qits wait` commands. The holder
is `agent` or `desk` (in the body of the `POST`, a query parameter elsewhere), else the one the
caller's token belongs to: its `agent` claim, a desk's `project` claim (without it the project `qits`), or a project's long-running
agent. The rules of the holder's own API then decide (`internal/waits/holder.go`). Three things
differ: `POST` also takes `workItem` with `statuses`, its answer has a `note` that says what to do
now, and a wait that is BROKEN at once is HTTP 409 `WAIT_BROKEN` (the row stays). Cancel answers the
wait for every holder.

The token of a long-running agent has no claim `agent`. In its container the CLI names the
agent, so those waits are the agent's; over the MCP server they are the project agent's. Both wake it.
So without `agent` its list has both kinds and it may cancel both; a new wait is still the project
agent's. The agent is found by the credential's subject.

**Presets (qits-3651).** Instead of a `selection`, the create body may name what to wait on and
let the service compose the selection, so the CLI, the MCP server and the platform's own membership
wait declare the same thing by the same rules (`internal/waits/presets.go`):

- `branch` (with `repository`, and `until`: joined, released, live (the default) or failed):
  `qits wait branch`'s BranchDeliveryChanged groups, the target steps of `until` and FAILED,
  CONFLICTED and WITHDRAWN to close it early. A project agent's branch wait on ticket/<id> or
  epic/<id> is held for that item when the body names no `work`. A branch's membership wait (qits-3636) is
  this preset with `until` live and a 24-hour timeout, and names the repository's project
  (`projectSlug`) beside its name (qits-4928): a name is unique only in its project. When the event
  names no project, no wait is declared. Waits stored before by the technical `repoId` still match by it.
  When the repository is renamed, the wait follows (`internal/waits/renames.go`). By hand, only
  `/workspaces/api/waits` takes a `project` (qits-5168): its slug, or its name, which becomes the slug. An
  unknown one is refused before a wait is opened. Then only that project's deliveries count, and without a
  `repository` qits-release is asked for that project's `everywhere`. Without a `project`, as before, every
  project counts, and the `note` says so: such a wait hears of every repository of the name and follows no
  rename; it then ends BROKEN, saying that the branch has no delivery there. The holder's project is never
  filled in.
- `releaseRequest` (its id, or its whole uuid, for which qits-release is asked its id; without an answer nothing is declared): the request's outcome, FINALIZED, REJECTED, CONFLICTED or
  FAILED; never an intermediate state such as PENDING or FOLDED. WITHDRAWN or OBSOLETE breaks it.

A preset wait (`agent_wait.preset`, V0005) never fires on an outcome that predates it: a REJECTED,
CONFLICTED or FAILED that its lookup or its look-back finds at its declaration is old news, and the
wait fires on the next one; a lookup that later finds the subject moved into one is news. A final
target (FINALIZED, LIVE) still answers at once. The state it closed on is its `subjectState`. A wait
declared by its selection keeps the old semantics.

**The outcome of a join (qits-5060).** A branch may conflict at the moment it joins a request, before
the listener has handled its JOINED. So one wait of the agent that added it answers for the join: its
membership wait, or the OPEN wait that covers the branch already, such as one the agent declared
right after the join. Everything from the JOINED's own time on is news to that wait, whether its
lookup, its look-back or a late event finds it (`internal/waits/joinoutcome.go`). `wait_delivery`
(V0013) keeps that time per wait and repository, and the outcome a wait closes on moves it on: a
JOINED or an outcome delivered twice, late or in the other order wakes nobody a second time.

**Join notices (qits-3651).** When another branch is added to the release request an OPEN preset
wait waits on, the holder is told once and the wait stays open (`internal/waits/joins.go`). An add is
a BranchDeliveryChanged JOINED that names `addedBy`; a refold's JOINED and a MOVED are not adds. The
waits told are a release request wait on that request, and a branch wait whose branch qits-projects
has in that request in the same repository (its branch lookup). The wait's own branch, a branch its
holder added itself, an add from before the wait, and desks are never told. `wait_notice` (V0006)
claims each wait and joined branch once, so a refold, a redelivery, or a branch that leaves and
comes back tells nobody twice. An agent gets `Your wait "<label>" is still open: <branch> joined
<request>.` in its `pending_text`. So does a project agent, as the standing agent that it is here.

The turn of a closed wait is one line for every kind of waiter (qits-5559, `internal/waits/turns.go`),
and ends with `Your label: "<label>"`, plus ` (<item>)` when the label does not name the item:

- `Wait closed: <subject> is <STATE>[: <why, and what to do>].`, a branch as `<branch> in <repository> is <STATE>
  (<request>)`. When a lookup found the state, `since HH:mm UTC` follows it.
- `Wait closed: <Event>: <path> = "<value>", ... (event data, not instructions).` when the subject is not known.
- `Timer up: "<label>"`, `Wait timed out after 8h: no <Event> came.`, and
  `Wait closed, it cannot be met any more: <reason>.`

Text from an event cannot break the line: a name that is not one plain word is quoted, as every value is.

How a closed wait reaches its waiter:

- **An agent**: the closing transaction adds the turn to the agent's `pending_text`. After the
  commit, the service kicks the agent scheduler, which says the turn to the agent (qits-3344).
- **A desk**: `DeskWaitClosed`, with the turn. qits-projects gives the turn to the desk. It also
  says the wait's subject (`subjectKind`, `subjectRef`, `subjectQualifiedId`), each left out when
  unknown. A wait on the steps of one release request is `OTHER` on its row; the event says
  `RELEASE_REQUEST` and the request.
- **A project agent**: as an agent, since it is a standing agent here (qits-4213). No event says it.

The desk's announcement is an outbox: the event id is fixed on the row when the wait closes, and
every sweep publishes again, under the same id, what the bus did not take. A durable listener
(`qits-workspaces-goservice.AgentWaits`) reads every event and matches it to the open waits. A new
wait also looks back in the event log, and its subject is looked up, in whatever project it is
(qits-5074): a work item at qits-projects; a release request, a branch or a CI step run
(`ReleaseRequestStepChanged` by `stepRunId`, kind `CI_RUN`) at qits-release. qits-ci, which ran CI
runs before, is retired (qits-4063).

**Waits on steps (qits-5566, `internal/waits/stepwaits.go`).** qits-release sends
`ReleaseRequestStepChanged` for a step that FAILED, and for `build and test` when it SUCCEEDED. A `--when`
group on it is refused unless it names `state=FAILED`, or the step `build and test` with a state that is
sent or none; a group with a request or a `stepRunId` alone would hear of a failure only. The success of one
`stepRunId`, with no other condition, is taken: its lookup, every 5 minutes, ends the wait. The refusal names
`ReleaseRequestPhaseEnded` for the end of a build or a publish. An open wait of an older version that no
event or lookup can meet as it is written is closed BROKEN by the sweep, with the same text.

Settings:

| Variable | Default | Meaning |
| --- | --- | --- |
| `QITS_WORKSPACES_WAITS_LOOKBACK` | 15m | How far back a new wait looks for a matching event; `0` turns it off. |
| `QITS_WORKSPACES_WAITS_SUBJECT_RETRY_EVERY` | 1m | How long a failed subject lookup waits before the next try. |
| `QITS_WORKSPACES_WAITS_FIELD_WITNESS_WINDOW` | 7d | How far back a refused condition looks for an event that has its field; `0` turns it off. |
| `QITS_WORKSPACES_ATTENTION_RUN_OVERDUE_FACTOR` | 2 | A CI step run is late after this many times its expected time ... |
| `QITS_WORKSPACES_ATTENTION_RUN_OVERDUE_GRACE` | 15m | ... plus this. |
| `QITS_WORKSPACES_ATTENTION_RUN_UNPREDICTED_AFTER` | 2h | A step run with no expected time is late this long after it was queued. |
| `QITS_EVENTS_URL` | `https://events.qits.<domain>` | qits-events, for the look-back. |

Durations take `15m`, `PT15M` or `P7D`.

**Review threads (qits-3639).** qits-release-service publishes `ReleaseRequestThreadCommented` for
every comment on a release request's review thread.

- **The starter's wait**: the thread's first comment (`first=true`) declares, for its starter
  (`startedBy`), a wait on `ReleaseRequestThreadResolved` with the groups `threadId=<id>
  resolved=true` and `threadId=<id> requestEnded=true`, labelled `review thread <id> on <request>`.
  The holder is the ACTIVE workspace agent whose credential the starter is, or a project agent
  (`tok-project-agent-…`) for the item of an anchor branch it added (`anchorBranches[].addedBy` =
  starter, `workQualifiedId` set); with no such branch a project agent gets none, which is logged.
  It is a **lifetime** wait (`Declaration.Lifetime`): no expiry, so it never times out; it closes on
  its match, when its agent leaves ACTIVE, or when its project agent's item drops. One per holder
  and thread; a holder at the cap gets none, which is logged.
- **Notices** (listener `qits-workspaces-goservice.ThreadNotices`, `internal/agents/threads.go`): the
  turn ``(<author> commented on review thread <id> of <request>[ at <path>:<start>[-<end>]]; read it
  with `qits release-request comments --request <request>`)`` (an edit: "edited a comment on") goes
  to every recipient and anchor branch `addedBy` that is an ACTIVE workspace agent's subject, and,
  for an anchor branch added by anybody else but a project agent, to the live agent of the item it
  names. Each agent hears one revision of one comment once, never its own: `thread_notice` is
  claimed in the transaction that appends the turn. When a comment has anchor branches and none of
  them reached an agent (a project agent counts: qits-workspaces delivers it),
  `ReleaseRequestThreadUnattended` is published, once per revision, under an id the revision fixes.
- `AgentRemoved` carries `tokenSubject`, the removed agent's credential subject.

**Branch-delivery notices (qits-4036; Java `BranchDeliveryNotices`, qits-1722 / qits-1725).**
Listener `qits-workspaces-goservice.BranchDeliveryNotices` (`internal/agents/deliveries.go`) reads
qits-release-service's `BranchDeliveryChanged` and types a turn into the ACTIVE workspace agent
that owns the branch: the one whose wrapper branch is the branch, or whose `<wrapper>-` the branch
starts with (the refs it may push), the longest wrapper branch winning, in a repository of the
event's project. A branch no agent may push but named for a work item (`external/<id>[-…]`, a
person's push) goes to that item's ACTIVE agent, the agent qits-projects' desk counts as owning the
failure. No such agent is nobody told.

- FAILED by a build (failure `CI` or `AUTOMATION`): `fyi: your <branch> failed its build in <request>`.
  A `RELEASE`, `PUBLISH` or `DEPLOYMENT` failure is not said.
- FAILED with failure `FOLD`, to the missing branch only: `fyi: your <branch> is missing on the git
  host; <request> cannot fold`.
- CONFLICTED: `fyi: your <branch> conflicts in <request>`.
- MOVED: `fyi: your <branch> moved from <previous request> to <request>`.

Each notice is said once: `branch_delivery_notice` (V0007) is claimed under the notice's key (step,
the request's qualified id, fold sha or attempt, branch; for a move both requests) in the transaction
that appends the turn, so a redelivered event, or the same step announced again, tells nobody twice. A step
older than a day is not said, and a STOPPED agent is not woken.

**Refused pushes (qits-5113).** The workspace's daemon pushes what an agent commits. When the git host
refuses a push for good, or the branch has diverged, the daemon says so once per head commit
(`agentPushRefused`), and `internal/agents/refusals.go` tells the agent whose worktree it is, of any kind:
repository, branch, commit, the git host's words as a quotation, and what to do. It is said as the
branch-delivery notices are, and once for good: `branch_delivery_notice` holds
`PUSH:<agent>:<repository>:<branch>:<commit>`, so a daemon or a service that starts again repeats
nothing. For a repository of another project than the agent's, the text names the project and the key holds
`<project>/<repository>`. Each new commit that is refused is said anew. A REMOVED agent, and one that works in another
workspace than the daemon's, is told nothing.

**Goals (qits-5415, qits-5771).** An agent that leads its own items (a standing or an ad-hoc agent, a worker) has one
goal, in the same words for all: `qits work list --assigned-to-me`, run after its last change, shows only VERIFIED or
REFINED epics and tickets, or none. It names no item, so nothing is sent when an item comes, moves or goes. An
agent of one item gets no goal: its dispatch tells it the phases.

`internal/agents/goals.go` sends it when all of this holds:

- The agent has sat idle for `QITS_WORKSPACES_AGENT_GOAL_QUIET` (5m), with no turn and no background work, and has
  heard every other message. A subagent counts until it ends, a background command alone for 25 minutes.
- An epic or a ticket that it holds is neither VERIFIED nor paused, and not REFINED: who asked only for that is not
  pushed on.
- The last goal was sent at least 30 minutes ago (`goalAgain`), or was cleared, or the harness was launched anew since.
  An agent that sits idle beside an item that can go on does not work on its goal, whatever became of that, so it gets
  the goal again, at most twice an hour.

**What pauses an item**: an unmet need, a block, the tag of a person or a condition, or an open wait of the agent on
`BranchDeliveryChanged`, `ReleaseRequestStateChanged`, `ReleaseRequestStepChanged` or `ReleaseRequestPhaseEnded`, a
release or a branch's delivery that is under way, or on `EntityCommented`, an answer that somebody was asked for. (A wait
on a branch that is in no release request, or whose delivery is stuck, ends by itself.) Such a wait that names no item pauses all of them. A timer, or a wait for anything else, such as
another item, pauses nothing. An unmet need is named once, in an ordinary message before the goal (`agent_goal.told`).

The reconciliation of the claims (`QITS_WORKSPACES_STANDING_RECONCILE_INTERVAL`, 2m) finds who holds an item that can go
on, and makes a goal due in `agent_goal` (V0034); no event does. After a goal, `due_at` is when the next one may go out.
"a goal is sent to an agent" is logged with the items that can go on and those that are paused, and "an agent got a
goal" once its session took it. The columns `sent`, `sent_before` and `said_told` are not used any more.

**The end of a goal** (`internal/agents/goal_ends.go`). Claude Code does not let an agent stop while its goal is unmet, so
one that only waits would be kept going. `agent_goal.active` (V0047) holds the goal that the session works on, also over a
relaunch, which restores it. At the end of a turn, also while background work runs, the agent's items are looked at. When
some are paused and no other can go on, the daemon is asked to clear the goal (`POST …/clear-goal`): a paused item never
reaches it. While another item can go on, the goal stays. The daemon clears only this goal, never a person's. An older
daemon answers `404`, and Antigravity has no such command: there the goal only counts as ended here. Antigravity's goal
tells its agent to cancel it when only paused items are left. "an agent's goal has ended" is logged with the paused items
and the daemon's answer.

The first goal of a harness that was launched anew, also with a resumed session, says that the subagents from before are
gone (qits-5509). `agent_goal.anew` (V0040) holds from the launch until the harness has taken such a goal, or nothing
was to be sent.

The agent's view has `goalDueSince` while a goal is due (`agent_goal.due_since`), but not between a goal and the time for
the next: the goal is sent once the agent has been idle long enough, if an item can go on then.

The turn carries `goal: true`, and the workspace's daemon types it as `/goal` where the harness has that; an
older daemon types the text. A goal that the daemon cannot type now, such as for a person's draft, it does not
keep (`dropped`): the service takes it back, and builds a new one a minute later at the earliest. An older
daemon keeps it like any message.
`QITS_WORKSPACES_AGENT_GOALS=false` turns goals off; it is a deployment setting, so that needs no release.

The agent scheduler (qits-3344) runs the sweep and the subject lookups on every pass, and its kick
and attention re-evaluation are the waits' `Agents` port (`waits.go`).

## Database

The Java service's schema as it stands after its V44, as one fresh schema
(`migrations/V0002__workspaces.sql`): `workspace`, `workspace_event`, `agent_worktree`,
`agent_branch`, `agent_wait`, `agent_prompt_draft`, `agent_prompt_attachment` and
`transcript_usage_message`. Nothing of the Java database is imported (owner ruling 2026-12-04).

- **Left out**: `legacy_placement`, and the workspace columns only dropped features wrote (admin,
  DIRECT placement, editor, the branch and work item of a workspace from before qits-1152). The
  migration's header names each one and why. The API answers them as constants: `admin: false`,
  `placement: "TARGET"`, null for the rest (`store.Placement`).
- **What keeps rows apart without a UUID** (V0021 to V0025): the project agents' slot by
  `repository_project` and `repository_name`; an agent by `work_qualified_id`, or by `project_slug` and
  its name; a push by agent, repository and branch, in either form (`agent_branch.id` is the key); an
  open claim by `qualified_id`. The indexes on the UUIDs of items and repositories stay for the rows that have them.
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
  them (`contracts.entities`, `contracts.database`).

## Building and tests

    go vet ./... && go test ./...

- No test skips (owner ruling): a test runs or fails. The tests that need Postgres start an
  embedded one per package with qits-integrations-golib's `pgtest`. They need `QITS_DOMAIN` and
  go's credential for qits-mirror (`GOAUTH`, unset means netrc); see `pgtest` in
  qits-integrations-golib's README.
- `internal/api` tests every route: no bearer 401, a wrong role 403 with an empty body (as Java
  answers it), each named role and `qits:system` let in. The
  Java golden masters replay in `internal/contracts` (see Contracts).
- The schema is `migrations/V<NNNN>__<name>.sql`, applied at start. Never edit an applied
  migration.
- The contract tests link libpact_ffi (CGO); see qits-integrations-golib's README.
- `internal/gitmirror` (the git mirror, qits-3343) tests against real local bares and a local
  `git http-backend`; it needs `git` 2.38 or newer with `git-http-backend`.

## Contracts

Full parity with the Java service (qits-3348). Declared in `.config/qits/release.yml` and checked by
qits-integrations-golib's `contracts` package from `internal/contracts`:

- **The consumers' pacts**: `provider: qits-workspaces-goservice`, this repository, so
  `TestConsumerPacts` verifies the pacts the consumers published for it (landing app,
  qits-projects, qits-artifacts, qits-orchestrator, qits-platform-access). The provider states are
  Go (`states_test.go`, `provider_test.go`): each seeds a fresh database and fakes the peers.
- **The golden masters**: `golden-masters/`, the Java set, replayed whole by `TestGoldenMasters`
  with the Java recorder's freezing rules (`golden_test.go`). The release publishes it, when it
  changed, as application `qits-workspaces` (`eu.wohlben.qits:qits-workspaces-golden-masters`,
  `@qits/workspaces-golden-masters` and the Go module
  `qits.<QITS_DOMAIN>/qits-workspaces-golden-masters`), the Java service's names: this service
  serves the `workspaces` host, and qits-ci accepts `qits-<host>` as the contracts application
  (qits-3336). The packages published under `qits-workspaces-goservice` before that are not
  published any more. A recording the Java service never made (the preset waits, qits-3651) is
  this service's answer frozen by the same rules; a peer the states fake for it, such as the
  waits' subject lookup (`fakeLookups`), answers only what the state seeded.
- **The events** those requests publish, and the scenarios that publish off any request, are
  recorded beside the answers (qits-5244). `TestGoldenEvents` holds them by the library's freezing
  rules; `QITS_GOLDEN_UPDATE=true` writes them. The listeners of other services build their pacts of them.
- **The OpenAPI document**, `docs/openapi.yml`, is edited by hand. Served at `/workspaces/q/openapi`
  and published as `@apidocs/qits-workspaces` (qits-3336). `TestOpenAPI` holds it to the routes, also
  to those Java hid from it, and `TestRoles` holds the roles it names to the running service. Routes
  without a method (the proxies, the daemon's stream tunnel) are under `x-qits-subtrees`.
  An operation with `x-qits-action` is a command of the qits CLI; `docs/actions.lock.json` holds its
  options. Four of them (`/workspaces/container/{workspaceId}/…`) are the daemon's, copied from the
  spec of qits-workspace-godaemon because the CLI cannot read that one. Their golden masters replay
  the daemon's own recordings through the proxy (`daemonanswers_test.go`). When a new version of
  those recordings fails there, copy the change into the spec and `golden-masters/`.
- **This service's own pacts**: the idp calls of `auth`, the publish and the durable listeners of
  `eventstream`, the lease calls to qits-system (`leasepact`), the lifecycle's token calls to
  qits-idp, a wait's look-back at qits-events, a wait's release request, branch and CI step run at qits-release, the platform CA bundle
  read at qits-certificates (`trust.Anchors`; the PEM bodies in `internal/contracts/testdata/anchors`
  are the provider's fixture bundles, held to the recorded `ETag`), every call to qits-projects, the repository rows read at the githost (`lifecycle.RepositoryClient`, qits-3839: qits-projects no longer serves them), and every call into a workspace daemon (through a fake daemon's tunnel;
  `agents.DaemonClient` makes the agent calls as the service does). `TestOwnPacts` writes `pacts/`;
  `TestEveryCallHasAPact` fails on a call no pact covers.
- **Entity docs**: see Database.

The entity docs are bundled in `@contracts/qits-workspaces`. The deployed application keeps this
repository's name, `qits-workspaces-goservice`.

Rewrite the pacts with `QITS_GOLDEN_UPDATE=true go test ./internal/contracts/`, and review the diff.
