package command

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestStateSnapshotPendingClassifiesStatStates(t *testing.T) {
	dir := t.TempDir()
	presentPath := filepath.Join(dir, "present.png")
	testutil.FailErr(t, "write present file", os.WriteFile(presentPath, []byte("png"), 0o600))
	emptyPath := filepath.Join(dir, "empty.png")
	testutil.FailErr(t, "write empty file", os.WriteFile(emptyPath, nil, 0o600))
	missingPath := filepath.Join(dir, "missing.png")
	// Treating a regular file as a parent directory forces ENOTDIR (not ErrNotExist).
	unreadablePath := filepath.Join(presentPath, "child.png")

	for _, tc := range []struct {
		name      string
		path      string
		wantState string
	}{
		{"present", presentPath, snapshotFileStatePresent},
		{"empty", emptyPath, snapshotFileStateEmpty},
		{"missing", missingPath, snapshotFileStateMissing},
		{"unreadable_stat_error", unreadablePath, snapshotFileStateUnreadable},
		{"unreadable_directory", dir, snapshotFileStateUnreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tctx := tools.ToolContext{Effects: tools.ToolEffects{Out: &tools.ToolInvocationOut{}}}
			stateSnapshotPending(tctx, "APP_SNAPSHOT", tc.path)
			details := tctx.Effects.Out.Facts.FeedbackFor(policycode.SnapshotPending).Details
			if details["snapshot_file_state"] != tc.wantState {
				t.Fatalf("snapshot_file_state = %v, want %q", details["snapshot_file_state"], tc.wantState)
			}
		})
	}
}
