package contracts_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/contracts"
	togglesgoldenmasters "qits.wohlben.eu/qits-toggles-golden-masters"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/drain"
)

// togglesPact is the drain's read of the toggle workspaces-go at qits-toggles (qits-3350), built
// from its golden masters (qits.<domain>/qits-toggles-golden-masters). It goes with the drain at
// the cutover (qits-3336).
func togglesPact(t *testing.T) contracts.ConsumerPact {
	toggles := contracts.MustReadGoldenMasters(t, togglesgoldenmasters.FS, "qits-toggles-service")
	return toggles.Pact(t, "qits-workspaces-goservice", nil, contracts.GoldenRow{
		Trigger: contracts.OnOperation("listAgents"), State: "toggle workspaces-go is declared", OperationID: "getToggleBoolean",
		Client: "internal/drain.Toggle.ask", Consumes: []string{"$"},
		Call: func(ctx context.Context, base string, op contracts.Operation) error {
			// The service's bearer, as httpx sends it.
			client := &http.Client{Transport: bearer{op.Params["authorization"]}}
			if (&drain.Toggle{URL: base, Slug: drain.ToggleSlug, Client: client}).On(ctx) {
				return errors.New("the toggle reads on; qits-toggles answered false")
			}
			return nil
		},
	})
}

// bearer sends every request with the Authorization it holds.
type bearer struct{ authorization string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", b.authorization)
	return http.DefaultTransport.RoundTrip(r)
}
