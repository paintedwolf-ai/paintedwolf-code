//go:build darwin || linux

package worker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSavedFolderReplacement(t *testing.T) {
	for _, kind := range []string{"file", "link"} {
		for _, shape := range []string{"empty", "child", "restricted", "replace folder"} {
			cases := []string{"land", "changed", "rollback"}
			if shape == "replace folder" {
				cases = append(cases, "new", "omitted")
			}
			for _, scenario := range cases {
				t.Run(kind+"/"+shape+"/"+scenario, func(t *testing.T) {
					project, err := filepath.EvalSymlinks(t.TempDir())
					testutil.FailErr(t, "project", err)
					item := filepath.Join(project, "item")
					control := t.TempDir()
					outside := filepath.Join(control, "nested", "child")
					write := func(path, body string) {
						t.Helper()
						testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(path), 0755))
						testutil.FailErr(t, "write", os.WriteFile(path, []byte(body), 0644))
					}
					write(outside, "outside")
					makeLeaf := func(path string) {
						t.Helper()
						if kind == "link" {
							testutil.FailErr(t, "link", os.Symlink(control, path))
						} else {
							write(path, "leaf")
						}
					}
					checkLeaf := func(path string) {
						t.Helper()
						if kind == "link" {
							target, err := os.Readlink(path)
							if err != nil || target != control {
								t.Fatalf("link: %q, %v", target, err)
							}
						} else {
							assertFileHolds(t, path, "leaf")
						}
					}
					folder := shape == "replace folder"
					child := filepath.Join(item, "nested", "child")
					if folder {
						write(child, "original")
						if scenario == "omitted" {
							write(filepath.Join(item, ".git", "config"), "private")
						}
						testutil.FailErr(t, "parent mode", os.Chmod(item, 0751))
					} else {
						makeLeaf(item)
					}
					f := layeredWorkerAt(t, fixtureMountedSelector(), project, workspace.Filesystem{})
					f.queue.Branches.SetWorkerWorkspaceManager(earlierFormatBranches{f.manager})
					task := f.claim(t)
					mode := os.FileMode(0755)
					if shape == "restricted" {
						mode = 0500
					}
					f.completeWithChange(t, task, func() {
						path := filepath.Join(task.WorkspaceRoot, "item")
						testutil.FailErr(t, "remove", os.RemoveAll(path))
						if folder {
							makeLeaf(path)
							return
						}
						testutil.FailErr(t, "folder", os.Mkdir(path, 0755))
						if shape != "empty" {
							write(filepath.Join(path, "child"), "worker")
						}
						testutil.FailErr(t, "mode", os.Chmod(path, mode))
						if mode == 0500 {
							t.Cleanup(func() {
								if info, err := os.Lstat(path); err == nil && info.IsDir() {
									_ = os.Chmod(path, 0700)
								}
							})
						}
					})
					switch scenario {
					case "new":
						write(filepath.Join(item, "added"), "project")
					case "changed":
						if folder {
							write(child, "changed")
						} else {
							testutil.FailErr(t, "replace", os.Remove(item))
							write(item, "changed")
						}
					}
					svc := newMergeServiceForFixture(t, f)
					history := &landingHistory{Store: sourceledger.New(f.db, filepath.Join(testbaseline.DataDir(t, f.db), "source-content"), sourceledger.Timing{})}
					if scenario == "rollback" {
						history.orderErr = errors.New("history unavailable")
					}
					svc.SourceLedger, svc.SourceHistory = history, history
					_, err = svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{})
					row, ok := f.queue.reads.Get(task.ID)
					if !ok {
						t.Fatal("worker missing")
					}
					assertFileHolds(t, outside, "outside")
					if scenario == "land" {
						testutil.FailErr(t, "land", err)
						if row.MergeStatus != api.WorkerMergeStatusMerged {
							t.Fatalf("status %v", row.MergeStatus)
						}
						if folder {
							checkLeaf(item)
							return
						}
						defer func() { _ = os.Chmod(item, 0700) }()
						info, err := os.Lstat(item)
						if err != nil || !info.IsDir() || info.Mode().Perm() != mode {
							t.Fatalf("folder: %v, %v", info, err)
						}
						if shape != "empty" {
							assertFileHolds(t, filepath.Join(item, "child"), "worker")
						}
						return
					}
					if scenario != "rollback" {
						overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
					} else if !errors.Is(err, history.orderErr) {
						t.Fatalf("rollback cause: %v", err)
					}
					if err == nil || row.MergeStatus != api.WorkerMergeStatusPending || len(history.records) != 0 {
						t.Fatalf("refusal: %v, %v", err, row.MergeStatus)
					}
					if !folder {
						if scenario == "changed" {
							assertFileHolds(t, item, "changed")
						} else {
							checkLeaf(item)
						}
						return
					}
					info, err := os.Lstat(item)
					if err != nil || !info.IsDir() || info.Mode().Perm() != 0751 {
						t.Fatalf("original folder: %v, %v", info, err)
					}
					expected := "original"
					switch scenario {
					case "new":
						assertFileHolds(t, filepath.Join(item, "added"), "project")
					case "changed":
						expected = "changed"
					case "omitted":
						assertFileHolds(t, filepath.Join(item, ".git", "config"), "private")
					}
					assertFileHolds(t, child, expected)
				})
			}
		}
	}
}
