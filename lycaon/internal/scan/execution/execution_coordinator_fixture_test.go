package execution

import (
	"testing"

	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
)

// publishTestSnapshot returns the manifest ID used to resolve scan input.
func publishTestSnapshot(t *testing.T, snapshots *sourcesnapshot.Store, projectDir string) string {
	t.Helper()
	snapshot, err := snapshots.EnsurePath(t.Context(), projectDir, sourcesnapshot.VerifyStat)
	testutil.FailErr(t, "publish source snapshot", err)
	return snapshot.ID
}
