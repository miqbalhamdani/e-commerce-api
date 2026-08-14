package blob_test

import (
	"testing"

	"github.com/escape/e-commerce-api/internal/testutil"
)

// TestMain exists only to tear down the shared MinIO container after the last
// test in this binary. See internal/testutil/shared.go.
func TestMain(m *testing.M) { testutil.Main(m) }
