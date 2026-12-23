package testutil

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil/testpath"
)

// CheckoutRoot returns the repository root containing the Go module.
func CheckoutRoot(t testing.TB) string {
	t.Helper()
	return filepath.Dir(testpath.ModuleRoot())
}
