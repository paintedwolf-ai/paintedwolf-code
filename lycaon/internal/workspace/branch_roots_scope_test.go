package workspace_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

// A branch's comparison, removal, and eviction share the same root scope:
// unchanged folders remove and evict cleanly; any file or folder written in a
// single-root branch or beside the project folders of a multi-root branch is
// preserved to recovery on removal and refuses eviction.
func TestBranchRootScopeAcrossRemovalAndEviction(t *testing.T) {
	for _, rootCount := range []int{1, 2} {
		for _, extra := range []string{"unchanged", "file", "dir"} {
			for _, op := range []string{"remove", "evict"} {
				name := func() string {
					kind := "one_folder"
					if rootCount == 2 {
						kind = "two_folders"
					}
					return kind + "/" + extra + "/" + op
				}()
				t.Run(name, func(t *testing.T) {
					state, err := filepath.EvalSymlinks(t.TempDir())
					testutil.FailErr(t, "resolve state", err)
					t.Setenv("LYCAON_CONFIG_DIR", state)

					rootA := t.TempDir()
					testutil.FailErr(t, "seed root A", os.WriteFile(filepath.Join(rootA, "a.txt"), []byte("a\n"), 0o644))
					sources := []projectroot.RootRef{{ID: "root-a", Label: "a", Path: rootA, IsPrimary: true}}
					if rootCount == 2 {
						rootB := t.TempDir()
						testutil.FailErr(t, "seed root B", os.WriteFile(filepath.Join(rootB, "b.txt"), []byte("b\n"), 0o644))
						sources = append(sources, projectroot.RootRef{ID: "root-b", Label: "b", Path: rootB})
					}

					branches := enginepaths.WorkerBranchesRootUnder(state)
					privateGit, err := workspace.OpenPrivateGit(branches)
					testutil.FailErr(t, "open private git", err)
					cpStore, err := checkpoint.NewStore(filepath.Join(state, "checkpoints"))
					testutil.FailErr(t, "new checkpoint store", err)
					coord, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
						RootDir:         enginepaths.WorkerRecoveryRootUnder(state),
						CheckpointStore: cpStore,
						GitStore:        privateGit.Store(),
						GitManager:      privateGit,
					})
					testutil.FailErr(t, "new coordinator", err)
					var moved []*recovery.InterruptedWorkingRecord
					mgr := workspace.NewManager(branches, platform.NewSelector(platform.Config{}), workspace.Filesystem{}).
						WithPrivateGit(privateGit).
						WithRecovery(coord)
					mgr.ReportMovedWork(func(_ context.Context, _ string, rec *recovery.InterruptedWorkingRecord) error {
						if rec != nil {
							moved = append(moved, rec)
						}
						return nil
					})
					t.Cleanup(mgr.GiveUpBranchRoot)

					binding, _, err := mgr.CreateWorkerBranch(t.Context(), sources, sources[0].ID, "job-scope")
					testutil.FailErr(t, "create branch", err)

					var extraPath, wantBody string
					switch extra {
					case "file":
						extraPath = filepath.Join(binding.Root, "stray.txt")
						wantBody = "keep-me\n"
						testutil.FailErr(t, "write stray file", os.WriteFile(extraPath, []byte(wantBody), 0o644))
					case "dir":
						dirPath := filepath.Join(binding.Root, "stray-dir")
						testutil.FailErr(t, "mkdir stray dir", os.MkdirAll(dirPath, 0o755))
						extraPath = filepath.Join(dirPath, "nested.txt")
						wantBody = "keep-nested\n"
						testutil.FailErr(t, "write nested file", os.WriteFile(extraPath, []byte(wantBody), 0o644))
					}

					if op == "remove" {
						testutil.FailErr(t, "destroy branch", mgr.DestroyWorkerWorkspace(t.Context(), binding))
						if extra == "unchanged" {
							if len(moved) != 0 {
								t.Fatalf("unchanged branch preserved %d recovery records, want 0", len(moved))
							}
							return
						}
						if len(moved) == 0 {
							t.Fatalf("removal dropped %s without preserving a recovery record", extra)
						}
						wantBase := filepath.Base(extraPath)
						var found bool
						for _, rec := range moved {
							_ = filepath.WalkDir(rec.QuarantineDir, func(path string, d os.DirEntry, walkErr error) error {
								if walkErr != nil || d.IsDir() || d.Name() != wantBase {
									return nil
								}
								if raw, readErr := os.ReadFile(path); readErr == nil && string(raw) == wantBody {
									found = true
								}
								return nil
							})
						}
						if !found {
							t.Fatalf("preserved recovery records %+v did not contain %s with expected bytes", moved, extraPath)
						}
						return
					}

					// Evict path.
					err = workspace.EvictJobTree(t.Context(), binding.Root, nil)
					if extra == "unchanged" {
						testutil.FailErr(t, "evict unchanged branch", err)
						return
					}
					if !errors.Is(err, workspace.ErrBranchRetained) {
						t.Fatalf("evict with %s = %v, want ErrBranchRetained", extra, err)
					}
					if _, statErr := os.Stat(extraPath); statErr != nil {
						t.Fatalf("eviction removed %s: %v", extraPath, statErr)
					}
				})
			}
		}
	}
}
