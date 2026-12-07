package logs_test

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"github.com/google/uuid"
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/logs"
)

// exporter keeps what the OTLP bridge would export.
type exporter struct {
	mu      sync.Mutex
	records []sdklog.Record
}

func (e *exporter) Export(_ context.Context, rs []sdklog.Record) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range rs {
		e.records = append(e.records, r.Clone())
	}
	return nil
}
func (e *exporter) Shutdown(context.Context) error   { return nil }
func (e *exporter) ForceFlush(context.Context) error { return nil }

// What reaches qits-observability is plain: ids and states as strings (live, an agent id arrived
// as [1,162,82,…] and a lease state as "unhandled: (leases.LeaseState) QUEUED").
func TestValuesReachTheExportAsPlainStrings(t *testing.T) {
	exp := &exporter{}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(exp)))
	log := logs.Plain(slog.New(otelslog.NewHandler("test", otelslog.WithLoggerProvider(lp))))
	id := uuid.MustParse("01a25225-9cdf-70ff-ac88-5df300bb64a6")
	other := uuid.MustParse("0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b")
	log.With("bound", &id).Warn("an agent", "agent", id, "state", leases.LeaseState("QUEUED"),
		"agents", []uuid.UUID{id, other}, "none", (*uuid.UUID)(nil), "error", errors.New("boom"), "count", 3,
		slog.Group("lease", "state", leases.StateRunning))
	want := map[string]string{
		"bound": id.String(), "agent": id.String(), "state": "QUEUED", "exception.message": "boom", "count": "3",
		"agents": `["` + id.String() + `","` + other.String() + `"]`, "lease": `{"state":"RUNNING"}`,
	}
	if len(exp.records) != 1 {
		t.Fatalf("%d records", len(exp.records))
	}
	got := map[string]attribute.Value{}
	exp.records[0].WalkAttributes(func(kv attribute.KeyValue) bool { got[string(kv.Key)] = kv.Value; return true })
	for k, w := range want {
		v, ok := got[k]
		if !ok {
			t.Errorf("%s is missing", k)
			continue
		}
		if s := v.Emit(); s != w {
			t.Errorf("%s = %s (%s), want %s", k, s, v.Type(), w)
		}
	}
	if got["agent"].Type() != attribute.STRING || got["state"].Type() != attribute.STRING {
		t.Errorf("not strings: %s %s", got["agent"].Type(), got["state"].Type())
	}
}
