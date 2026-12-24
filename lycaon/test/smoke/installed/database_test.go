//go:build integration && (darwin || linux)

package installed_test

import (
	"os"
	"testing"

	"github.com/lycaon/lycaon/test/smoke/internal/databasejourney"
)

// TestInstalledSessionDatabase uses the same isolated credential probe as
// unsigned candidate preparation, independently of the development server.
func TestInstalledSessionDatabase(t *testing.T) {
	if testing.Short() || os.Getenv("PW_REQUIRE_NATIVE_QUAL") != "1" {
		t.Skip("requires the native qualification lane")
	}
	databasejourney.Run(t, "installed.py", "--core", os.Getenv("LYCAON_DOCUMENT_CORE_BINARY"),
		"--payload", os.Getenv("PW_QUAL_ENGINE_ROOT"))
}
