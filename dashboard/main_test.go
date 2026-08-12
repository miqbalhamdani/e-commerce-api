package dashboard

import (
	"testing"

	"github.com/escape/e-commerce-api/internal/testutil"
)

// TestMain exists only to tear down the shared test containers after the last
// test in this binary. The Postgres, Redis and MinIO containers are started once
// per package and outlive individual tests (each test still gets its own
// database / logical redis db / bucket — see internal/testutil/shared.go), so
// t.Cleanup cannot own them.
func TestMain(m *testing.M) { testutil.Main(m) }
