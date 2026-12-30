package command

import (
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"os"
	"path/filepath"
	"testing"
)

func TestRenderedRunningTerminalCaptureHasSuccessfulTypedResult(t *testing.T) {
	captured := bgprocess.PTYCaptureResult{
		Screen:   bgprocess.ScreenSnapshot{Cols: 80, Rows: 2, Lines: []string{"board", "your move"}},
		TimedOut: true,
	}
	snapshot := TerminalCaptureSnapshot(captured, "game", terminalScreenText(captured.Screen))
	result := CommandResultFromOutcome(RunOutcome{Snapshot: snapshot, Terminal: &captured}, confine.LocalNetworkGrant{}, nil)
	if !result.OK || result.ExitCode != 0 || snapshot.HasExit || snapshot.Tail != "board\nyour move" {
		t.Fatalf("running capture: result=%+v snapshot=%+v", result, snapshot)
	}
}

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
		name        string
		path        string
		wantPresent bool
		wantEmpty   bool
		wantMissing bool
	}{
		{"present", presentPath, true, false, false},
		{"empty", emptyPath, false, true, false},
		{"missing", missingPath, false, false, true},
		{"unreadable_stat_error", unreadablePath, false, false, false},
		{"unreadable_directory", dir, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tctx tools.ToolContext
			tctx.Effects.Out = &tools.ToolInvocationOut{}
			stateSnapshotPending(tctx, "APP_SNAPSHOT", tc.path)
			details := tctx.Effects.Out.Facts.FeedbackFor(policycode.SnapshotPending).Details
			if details["snapshot_file_present"] != tc.wantPresent ||
				details["snapshot_file_empty"] != tc.wantEmpty ||
				details["snapshot_file_missing"] != tc.wantMissing {
				t.Fatalf("snapshot facts = %+v, want present=%v empty=%v missing=%v",
					details, tc.wantPresent, tc.wantEmpty, tc.wantMissing)
			}
			if _, ok := details["snapshot_file_state"]; ok {
				t.Fatalf("unexpected undeclared snapshot_file_state in details: %+v", details)
			}
		})
	}
}
