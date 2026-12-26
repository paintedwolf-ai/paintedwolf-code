//go:build !windows

package repochange

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestReferenceStateComesFromOrdinaryFilesOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "HEAD")
	testutil.FailErr(t, "write HEAD", os.WriteFile(path, []byte("ref: refs/heads/main\n"), 0o600))
	gittest.RequireOrdinaryFile(t, path, 0, func() string {
		if readRefFileState(path).exists {
			return "present"
		}
		return ""
	})
}
