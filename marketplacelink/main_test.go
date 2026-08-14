package marketplacelink

import (
	"testing"

	"github.com/escape/e-commerce-api/internal/testutil"
)

// TestMain exists only to tear down the shared test containers after the last
// test in this binary. The Postgres container is started once per package and
// outlives individual tests (each test still gets its own database — see
// internal/testutil/shared.go), so t.Cleanup cannot own it.
func TestMain(m *testing.M) { testutil.Main(m) }
