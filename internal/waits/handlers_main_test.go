package waits_test

import (
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// TestMain runs the package's embedded Postgres. The one TestMain of this
// test binary: the package's other test files must not declare another.
func TestMain(m *testing.M) { testkit.Main(m) }
