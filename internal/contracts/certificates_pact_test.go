package contracts_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pact-foundation/pact-go/v2/consumer"
	"github.com/pact-foundation/pact-go/v2/matchers"
	certificatesgoldenmasters "qits.wohlben.eu/qits-certificates-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-integrations-golib/trust"
)

// anchorsStates are the recorded anchors states, each with its PEM bundle in testdata/anchors.
var anchorsStates = []struct{ name, file string }{
	{"one ACTIVE anchor", "one-active-anchor.pem"},
	{"one ACTIVE and one PENDING anchor", "one-active-and-one-pending-anchor.pem"},
}

// certificatesPact is the platform CA bundle read at qits-certificates (qits-3451), and the
// public certificate's fetch (qits-3258, below):
// trust.Anchors polls it for a new lease's QITS_TRUST_ANCHORS. The client asks for the PEM
// form (Accept: application/x-pem-file) and reads the whole body and the ETag. The golden
// masters record the JSON form only, so the PEM body comes from testdata: the provider's
// fixture bundle of the state, held to the recording by its ETag (the SHA-256 of the bundle).
func certificatesPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, certificatesgoldenmasters.FS, "qits-certificates-service")
	p := contracts.ConsumerPact{Consumer: "qits-workspaces-goservice", Provider: gm.Repository,
		Via: contracts.ViaModule(t, "qits-integrations-golib")}
	for _, s := range anchorsStates {
		op, err := gm.Operation(s.name, "getAnchors")
		if err != nil {
			t.Fatal(err)
		}
		bundle := anchorsBundle(t, op, s.file)
		etag, _ := op.ResponseHeader("ETag")
		params := map[string]any{}
		for k, v := range op.Params {
			params[k] = v
		}
		p.Rows = append(p.Rows, contracts.Row{
			Trigger: contracts.OnSchedule("trust.Anchors.Run"), State: s.name, Params: params, OperationID: op.OperationID,
			Exchange: func(i *consumer.V4UnconfiguredInteraction) *consumer.V4InteractionWithResponse {
				return i.WithRequest(consumer.Method(op.Method), op.Path, func(b *consumer.V4RequestBuilder) {
					b.Header("Accept", matchers.S(trust.PEMType))
				}).WillRespondWith(op.Status, func(b *consumer.V4ResponseBuilder) {
					b.Header("ETag", matchers.Term(etag, ".+"))
					b.Body(trust.PEMType, bundle)
				})
			},
			Call: func(ctx context.Context, base string) error {
				a := trust.NewAnchors(base+op.Path, nil)
				if err := a.Poll(ctx); err != nil {
					return err
				}
				if !bytes.Equal(a.PEM(), bundle) {
					return fmt.Errorf("the anchors hold %q", a.PEM())
				}
				return nil
			},
		})
	}
	// The certificate held in memory (qits-3258): tlscert's fetch of the public certificate, in
	// the same pact file, since the same library makes both calls.
	fetch := contracts.CertificatesPact(t, certificatesgoldenmasters.FS, contracts.CertificatesCalls{Fetch: tlscert.PactFetch})
	p.Rows = append(p.Rows, fetch.Rows...)
	return p
}

// anchorsBundle is the PEM bundle of a state, refused unless its SHA-256 is the recorded ETag.
func anchorsBundle(t *testing.T, op contracts.Operation, file string) []byte {
	t.Helper()
	bundle, err := os.ReadFile(filepath.Join("testdata", "anchors", file))
	if err != nil {
		t.Fatal(err)
	}
	etag, ok := op.ResponseHeader("ETag")
	sum := sha256.Sum256(bundle)
	if !ok || strings.Trim(etag, `"`) != hex.EncodeToString(sum[:]) {
		t.Fatalf("testdata/anchors/%s is not the bundle %q records (ETag %s)", file, op.State, etag)
	}
	return bundle
}
