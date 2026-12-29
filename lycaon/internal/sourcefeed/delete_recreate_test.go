package sourcefeed

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestHostDeleteRecordsAbsenceSoRecreatedFileIsNotSuppressed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "removed.txt")
	testutil.FailErr(t, "seed file", os.WriteFile(path, []byte("original\n"), 0o644))
	testutil.FailErr(t, "host delete", os.Remove(path))

	prepared, err := prepareChanges([]Change{{
		ProjectID:     "proj-del",
		WorkspaceID:   "ws-del",
		WorkspaceKind: api.SourceWorkspaceKindProject,
		RootID:        "r1",
		Path:          "removed.txt",
		AbsPath:       path,
		Op:            api.SourceChangeOpDelete,
		Origin:        api.SourceChangeOriginAgent,
	}}, false)
	testutil.FailErr(t, "prepareChanges delete", err)
	if len(prepared.writePaths) != 1 {
		t.Fatalf("writePaths len = %d, want 1", len(prepared.writePaths))
	}
	if prepared.writePaths[0].preCaptured == nil || !prepared.writePaths[0].preCaptured.absent {
		t.Fatalf("delete writePath preCaptured = %+v, want &hostWriteState{absent: true}", prepared.writePaths[0].preCaptured)
	}

	// Simulate an external recreate landing before host writePaths are delivered.
	testutil.FailErr(t, "external recreate before delivery", os.WriteFile(path, []byte("recreated externally\n"), 0o644))
	noteHostWritePaths(prepared.writePaths)

	if isRecentHostWrite(path) {
		t.Fatal("recreated file was misattributed as our delete echo and suppressed")
	}
}
