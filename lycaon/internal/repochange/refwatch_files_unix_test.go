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
	dir := t.TempDir()
	path := filepath.Join(dir, "HEAD")
	testutil.FailErr(t, "write HEAD", os.WriteFile(path, []byte("ref: refs/heads/main\n"), 0o600))
	surfaces := refSurfaces{gitDir: dir, commonDir: dir}
	gittest.RequireOrdinaryFile(t, path, 0, func() string {
		state, err := surfaces.read(path, readRefFile)
		if err == nil && state.own.exists {
			return "present"
		}
		return ""
	})
}
