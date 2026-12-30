# nodes-control golden masters (copy)

- Committed copy of nodes-control-goservice's golden masters, release `2026.1230.160517`
  (module `qits.wohlben.eu/nodes-control-golden-masters` at v0.20261230.160517), project `nodes`.
- A copy because no repository of the project qits may name a module of another
  project in go.mod (qits-5163).
- nodes-control-goservice verifies this service's published pact in its own
  release (fetch deployed pacts).
- What this service calls: the container API of section 14 of nodes-control's contract, the
  nodes, their resources (qits-5341) and what each service may use there (qits-5808, `internal/contracts/nodescontrol_pact_test.go`).
- Refresh by hand when this service's calls to it change, from the released
  module:

      rm -rf golden-masters && cp -r "$(go mod download -json qits.wohlben.eu/nodes-control-golden-masters@<version> | jq -r .Dir)/golden-masters" . && chmod -R u+w golden-masters
