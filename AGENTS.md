# AGENTS.md: qits-workspaces-goservice

The Go qits-workspaces. README.md says what it does; this file is the rules for changing it.

## Build

    go vet ./... && go test ./...

No test skips: a test runs or fails. The Postgres tests start an embedded Postgres (pgtest, README.md
"Building and tests"); a test package that needs one calls `testkit.Main` from its `TestMain`.

## Rules

- **Behaviour follows the Java service** (`qits-workspaces-service`): routes, roles, status codes,
  refusals, event names and payloads. When it changes there, change it here.
- **The API is generated.** `docs/openapi.yml` is the source of `internal/apigen` (README.md, "The
  generated API"): change the document, generate, then the code.
- **Roles are the route table's.** An operation's roles are in `internal/api`, by Java controller.
- **No open mode.** A missing setting stops the start (owner ruling): no bypass flag, not for dev
  and not for tests. Tests sign tokens with the fake idp in `internal/testkit`.
- **No Docker socket, no qits-containers client, no admin workspaces** (owner rulings 2026-12-07).
  A workspace container is started by a runner through a qits-system lease, or placed on a node
  through nodes-control while the table `placement_node` lists nodes (qits-5341). `admin: true` is
  refused, but for a person's ad-hoc agent, where it is a role and no Docker (qits-5065).
- **Contracts are the library's.** Declare them in `.config/qits/release.yml` and call
  qits-integrations-golib `contracts` from `internal/contracts`; keep no contract logic here. One
  exception: the replay of the Java golden masters (`golden_test.go`) freezes as the Java recorder
  did, which the library's freezer does not. The events are the library's again (`TestGoldenEvents`):
  one that another service listens to needs a recording that holds every field it reads. A new
  outbound call needs a pact row or a library kit (`TestEveryCallHasAPact`); a new operation needs a
  golden master.
- A Postgres query is SQL in `internal/store/queries`, compiled by sqlc on pgx (`sqlc.yaml`); run
  `sqlc generate` and commit the generated code. Every query has a test on the embedded Postgres.
- Never edit an applied migration; add `V<next>__<name>.sql`.
- The module path is `qits.<QITS_DOMAIN>/qits-workspaces-goservice`; the domain is never built into
  addresses, which come from the environment.
