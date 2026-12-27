package daemonhost_test

import (
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
)

func TestReleasedSince(t *testing.T) {
	const since = "2026.1227.100225"
	for version, want := range map[string]bool{
		since: true, "2026.1227.100226": true, "2027.101.1": true, "2026.1227.90000": false, "2026.1222.221838": false,
		"": false, "dev": false, "2026.1228": false, "2026.1228.x": false,
	} {
		if got := daemonhost.ReleasedSince(version, since); got != want {
			t.Errorf("%q: %v", version, got)
		}
	}
}
