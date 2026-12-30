package workerplacement

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRestoredBranchPrecedesADamagedRegistry(t *testing.T) {
	for _, damage := range []string{"unreadable", "unknown folder"} {
		t.Run(damage, func(t *testing.T) {
			state := t.TempDir()
			if damage == "unknown folder" {
				testutil.FailErr(t, "record unknown folder", save(state, Registry{
					FormatVersion: registryFormat, Branches: map[string]string{BranchKey("key", "job"): "missing"},
				}))
			} else {
				testutil.FailErr(t, "damage registry", os.WriteFile(registryPath(state), []byte("{"), 0o600))
			}
			raw, err := os.ReadFile(registryPath(state))
			testutil.FailErr(t, "read damaged bytes", err)
			if root, placed, err := PhysicalBranchRoot(state, "key", "job"); !errors.Is(err, ErrUnknownRegistryFormat) || root != "" || placed {
				t.Errorf("absent tree resolved to %q, placed=%v, err=%v", root, placed, err)
			}
			restored := filepath.Join(enginepaths.WorkerBranchesRootUnder(state), "key", "job")
			testutil.FailErr(t, "restore tree", os.MkdirAll(restored, 0o700))
			if root, placed, err := PhysicalBranchRoot(state, "key", "job"); err != nil || root != restored || placed {
				t.Errorf("restored tree resolved to %q, placed=%v, err=%v", root, placed, err)
			}
			after, err := os.ReadFile(registryPath(state))
			if err != nil || string(after) != string(raw) {
				t.Fatalf("registry changed during lookup: %q, %v", after, err)
			}
		})
	}
}

func TestPlacedBranchCannotReplaceARedirectedStateTree(t *testing.T) {
	for _, part := range []string{"key", "job"} {
		t.Run(part, func(t *testing.T) {
			state := t.TempDir()
			folder := placedFolder(t, state)
			testutil.FailErr(t, "record location", RecordBranch(t.Context(), state, folder.ID, "key", "job"))
			target := t.TempDir()
			link := filepath.Join(enginepaths.WorkerBranchesRootUnder(state), "key")
			if part == "job" {
				link = filepath.Join(link, "job")
			}
			testutil.FailErr(t, "create base", os.MkdirAll(filepath.Dir(link), 0o700))
			testutil.FailErr(t, "redirect branch", os.Symlink(target, link))
			if root, placed, err := PhysicalBranchRoot(state, "key", "job"); err == nil || root != "" || placed {
				t.Fatalf("redirected tree resolved to %q, placed=%v, err=%v", root, placed, err)
			}
		})
	}
}
