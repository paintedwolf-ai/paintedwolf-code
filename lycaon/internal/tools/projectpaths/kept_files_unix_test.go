//go:build darwin || linux

package projectpaths_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A kept file is open to tools unless the file it is a version of is protected.
func TestToolsReachAKeptFileLikeItsTarget(t *testing.T) {
	const folderEnv, targetEnv = "PW_TEST_KEPT_FOLDER", "PW_TEST_KEPT_TARGET"
	if folder := os.Getenv(folderEnv); folder != "" {
		notes := os.Getenv("PW_TEST_KEPT_NOTES")
		_, err := fseffect.KeepStagedNotes(notes, notes)
		testutil.FailErr(t, "keep notes", err)
		_, err = fseffect.HoldStaged(folder, hidden, os.Getenv(targetEnv))
		testutil.FailErr(t, "stage", err)
		os.Exit(0)
	}
	for target, want := range map[string][]string{
		"ordinary.txt": {"list", "read", "survey", "write"},
		".env":         nil,
	} {
		t.Run(target, func(t *testing.T) {
			tc, root := readSessionContext(t)
			notes := t.TempDir()
			child := exec.Command(os.Args[0], "-test.run=^TestToolsReachAKeptFileLikeItsTarget$") //nolint:gosec // The test binary runs itself.
			child.Env = append(os.Environ(), folderEnv+"="+root, targetEnv+"="+target, "PW_TEST_KEPT_NOTES="+notes)
			if out, err := child.CombinedOutput(); err != nil {
				t.Fatalf("stopped write: %v: %s", err, out)
			}
			// A folder that is not empty is never removed, so it is kept.
			testutil.FailErr(t, "fill", os.MkdirAll(filepath.Join(root, hidden, "of another program"), 0o700))
			kept, err := fseffect.SettleStaged(notes)
			testutil.FailErr(t, "settle", err)
			if len(kept) != 1 {
				t.Fatalf("kept = %v", kept)
			}
			if ways := waysToHidden(t, tc, root); !slices.Equal(ways, want) {
				t.Errorf("reached by %v, want %v", ways, want)
			}
		})
	}
}
