//go:build linux || darwin

package worker

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type promoteCaptureHook func()

func (h promoteCaptureHook) RecordPromotedPrimaryPaths(context.Context, string, []tools.PrimaryMutation) {
	if h != nil {
		h()
	}
}

type promoteSessionHook struct {
	onListLive func()
}

func (h promoteSessionHook) ListPendingOverlayPromote(context.Context, string) ([]api.WorkerTask, error) {
	return nil, nil
}

func (h promoteSessionHook) ListLiveOverlaysForSession(context.Context, string) ([]api.WorkerTask, error) {
	if h.onListLive != nil {
		h.onListLive()
	}
	return nil, nil
}

func TestLiveNoopAndDropObservedAcrossLanding(t *testing.T) {
	type scenario struct {
		name         string
		besideWrite  bool
		action       api.WorkerPromoteResolutionAction
		mutateAt     string // "before_first", "before_settle"
		mutateSide   string // "worker", "project"
		mutateKind   string // "content", "perm", "new_file"
		wantErrSub   string
	}
	cases := []scenario{
		{name: "equal_alone_worker_before_first", mutateAt: "before_first", mutateSide: "worker", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "equal_alone_worker_before_settle", mutateAt: "before_settle", mutateSide: "worker", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "equal_alone_project_before_first", mutateAt: "before_first", mutateSide: "project", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "equal_beside_write_worker_before_first", besideWrite: true, mutateAt: "before_first", mutateSide: "worker", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "equal_beside_write_worker_before_settle", besideWrite: true, mutateAt: "before_settle", mutateSide: "worker", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "equal_beside_write_project_before_first", besideWrite: true, mutateAt: "before_first", mutateSide: "project", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "equal_perm_only_worker_before_settle", mutateAt: "before_settle", mutateSide: "worker", mutateKind: "perm", wantErrSub: "same.txt"},
		{name: "equal_perm_only_project_before_first", mutateAt: "before_first", mutateSide: "project", mutateKind: "perm", wantErrSub: "same.txt"},
		{name: "drop_alone_worker_before_first", action: api.WorkerPromoteResolutionActionDrop, mutateAt: "before_first", mutateSide: "worker", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "drop_alone_worker_before_settle", action: api.WorkerPromoteResolutionActionDrop, mutateAt: "before_settle", mutateSide: "worker", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "drop_beside_write_worker_before_settle", besideWrite: true, action: api.WorkerPromoteResolutionActionDrop, mutateAt: "before_settle", mutateSide: "worker", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "keep_ours_worker_before_settle", besideWrite: true, action: api.WorkerPromoteResolutionActionKeepOurs, mutateAt: "before_settle", mutateSide: "worker", mutateKind: "content", wantErrSub: "same.txt"},
		{name: "drop_perm_only_project_before_first", action: api.WorkerPromoteResolutionActionDrop, mutateAt: "before_first", mutateSide: "project", mutateKind: "perm", wantErrSub: "same.txt"},
		{name: "new_file_under_new_name_before_settle", besideWrite: true, mutateAt: "before_settle", mutateSide: "worker", mutateKind: "new_file", wantErrSub: "late.txt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, task, w := claimReportFolder(t, "baseline")
			testutil.FailErr(t, "seed same in project", os.WriteFile(filepath.Join(f.source, "same.txt"), []byte("equal\n"), 0o644))
			w.writeBytes("same.txt", []byte("equal\n"))
			if tc.besideWrite {
				w.write("main.go")
			}
			f.completeUnsealed(t, task)
			origMain, err := os.ReadFile(filepath.Join(f.source, "main.go"))
			testutil.FailErr(t, "read orig main", err)

			mutated := false
			mutate := func() {
				if mutated {
					return
				}
				mutated = true
				targetRoot := w.root
				if tc.mutateSide == "project" {
					targetRoot = f.source
				}
				switch tc.mutateKind {
				case "content":
					testutil.FailErr(t, "mutate content", os.WriteFile(filepath.Join(targetRoot, "same.txt"), []byte("changed during landing\n"), 0o644))
				case "perm":
					testutil.FailErr(t, "mutate perm", os.Chmod(filepath.Join(targetRoot, "same.txt"), 0o755))
				case "new_file":
					testutil.FailErr(t, "create late file", os.WriteFile(filepath.Join(w.root, "late.txt"), []byte("new\n"), 0o644))
				}
			}

			svc := newMergeServiceForFixture(t, f)
			if tc.mutateAt == "before_first" {
				svc.Captures = promoteCaptureHook(mutate)
			} else {
				svc.Sessions = promoteSessionHook{onListLive: mutate}
			}
			var in api.PromoteOverlayInput
			if tc.action != "" {
				in.Resolutions = []api.WorkerPromoteResolution{{Path: "same.txt", Action: tc.action}}
			}
			_, err = svc.PromoteOverlay(t.Context(), "", task.ID, in)
			if err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("PromoteOverlay err = %v, want substring %q", err, tc.wantErrSub)
			}
			// Rolled back: main.go is untouched and task stays pending.
			assertFileHolds(t, filepath.Join(f.source, "main.go"), string(origMain))
			gotTask, ok := f.queue.Get(task.ID)
			if !ok || gotTask.MergeStatus != api.WorkerMergeStatusPending {
				t.Fatalf("task status = %v (ok=%v), want pending", gotTask, ok)
			}
		})
	}
}

func TestLiveDropSpecialAndOversizedEntries(t *testing.T) {
	kinds := []string{"link", "pipe", "folder", "oversized"}
	for _, kind := range kinds {
		for _, mutateDuring := range []bool{false, true} {
			name := kind + "/unchanged"
			if mutateDuring {
				name = kind + "/changed"
			}
			t.Run(name, func(t *testing.T) {
				f, task, w := claimReportFolder(t, "baseline")
				w.write("main.go")
				var dropPath string
				switch kind {
				case "link":
					dropPath = "drop-link"
					testutil.FailErr(t, "seed link", os.Symlink("target-a", filepath.Join(w.root, dropPath)))
				case "pipe":
					// Replace baseline regular file with a pipe in the worker folder.
					dropPath = "before/child"
					testutil.FailErr(t, "remove child", os.Remove(filepath.Join(w.root, dropPath)))
					testutil.FailErr(t, "create pipe", syscall.Mkfifo(filepath.Join(w.root, dropPath), 0o600))
				case "folder":
					dropPath = "drop-dir"
					testutil.FailErr(t, "mkdir", os.Mkdir(filepath.Join(w.root, dropPath), 0o755))
					testutil.FailErr(t, "seed child", os.WriteFile(filepath.Join(w.root, dropPath, "nested.txt"), []byte("x\n"), 0o644))
				case "oversized":
					dropPath = "huge.bin"
					big := bytes.Repeat([]byte("a"), promoteConflictMaxFileBytes+1024)
					testutil.FailErr(t, "write huge file", os.WriteFile(filepath.Join(w.root, dropPath), big, 0o644))
				}
				f.completeUnsealed(t, task)
				origMain, err := os.ReadFile(filepath.Join(f.source, "main.go"))
				testutil.FailErr(t, "read orig main", err)

				svc := newMergeServiceForFixture(t, f)
				if mutateDuring {
					mutated := false
					svc.Sessions = promoteSessionHook{onListLive: func() {
						if mutated {
							return
						}
						mutated = true
						p := filepath.Join(w.root, dropPath)
						switch kind {
						case "link":
							testutil.FailErr(t, "remove link", os.Remove(p))
							testutil.FailErr(t, "relink", os.Symlink("target-b", p))
						case "pipe":
							testutil.FailErr(t, "chmod pipe", os.Chmod(p, 0o640))
						case "folder":
							testutil.FailErr(t, "chmod folder", os.Chmod(p, 0o700))
						case "oversized":
							f, openErr := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
							testutil.FailErr(t, "open huge", openErr)
							_, writeErr := f.Write([]byte("more"))
							testutil.FailErr(t, "append huge", writeErr)
							testutil.FailErr(t, "close huge", f.Close())
						}
					}}
				}

				resolutions := []api.WorkerPromoteResolution{{Path: dropPath, Action: api.WorkerPromoteResolutionActionDrop}}
				if kind == "folder" {
					resolutions = append(resolutions, api.WorkerPromoteResolution{Path: dropPath + "/nested.txt", Action: api.WorkerPromoteResolutionActionDrop})
				}
				res, err := svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{Resolutions: resolutions})
				if !mutateDuring {
					testutil.FailErr(t, "land with drop", err)
					if res.Status != api.WorkerMergeStatusMerged {
						t.Fatalf("status = %v, want merged", res.Status)
					}
					assertFileHolds(t, filepath.Join(f.source, "main.go"), "package changed\n")
					return
				}
				if err == nil || !strings.Contains(err.Error(), dropPath) {
					t.Fatalf("PromoteOverlay err = %v, want path %q", err, dropPath)
				}
				assertFileHolds(t, filepath.Join(f.source, "main.go"), string(origMain))
				gotTask, ok := f.queue.Get(task.ID)
				if !ok || gotTask.MergeStatus != api.WorkerMergeStatusPending {
					t.Fatalf("task status = %v (ok=%v), want pending", gotTask, ok)
				}
			})
		}
	}
}

func TestLiveDropUnreadableEntryFailsClosedAndNamesPath(t *testing.T) {
	f, task, w := claimReportFolder(t, "baseline")
	w.write("main.go")
	lockedDir := filepath.Join(w.root, "locked")
	testutil.FailErr(t, "mkdir locked", os.Mkdir(lockedDir, 0o755))
	testutil.FailErr(t, "seed locked child", os.WriteFile(filepath.Join(lockedDir, "secret.txt"), []byte("x\n"), 0o644))
	f.completeUnsealed(t, task)
	origMain, err := os.ReadFile(filepath.Join(f.source, "main.go"))
	testutil.FailErr(t, "read orig main", err)

	svc := newMergeServiceForFixture(t, f)
	locked := false
	svc.Captures = promoteCaptureHook(func() {
		if locked {
			return
		}
		locked = true
		testutil.FailErr(t, "chmod locked 000", os.Chmod(lockedDir, 0o000))
	})
	t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o755) })

	_, err = svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{
			{Path: "locked", Action: api.WorkerPromoteResolutionActionDrop},
			{Path: "locked/secret.txt", Action: api.WorkerPromoteResolutionActionDrop},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "locked/secret.txt") {
		t.Fatalf("PromoteOverlay err = %v, want locked/secret.txt", err)
	}
	assertFileHolds(t, filepath.Join(f.source, "main.go"), string(origMain))
	gotTask, ok := f.queue.Get(task.ID)
	if !ok || gotTask.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("task status = %v (ok=%v), want pending", gotTask, ok)
	}
}

func TestHunkResolutionReopensWhenProjectShortenedOrDeleted(t *testing.T) {
	for _, mutation := range []string{"shortened", "deleted"} {
		t.Run(mutation, func(t *testing.T) {
			f, task, w := claimReportFolder(t, "baseline")
			testutil.FailErr(t, "seed main", os.WriteFile(filepath.Join(f.source, "main.go"), []byte("line1\nline2\nline3\nline4\nline5\n"), 0o644))
			w.writeBytes("main.go", []byte("line1\nworker2\nline3\nline4\nline5\n"))
			f.completeUnsealed(t, task)
			testutil.FailErr(t, "project edit", os.WriteFile(filepath.Join(f.source, "main.go"), []byte("line1\nproject2\nline3\nline4\nline5\n"), 0o644))

			svc := newMergeServiceForFixture(t, f)
			_, err := svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{})
			overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())

			if mutation == "shortened" {
				testutil.FailErr(t, "shorten project", os.WriteFile(filepath.Join(f.source, "main.go"), []byte("only1\n"), 0o644))
			} else {
				testutil.FailErr(t, "delete project", os.Remove(filepath.Join(f.source, "main.go")))
			}
			_, err = svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{
				Resolutions: []api.WorkerPromoteResolution{{
					Path:   "main.go",
					Action: api.WorkerPromoteResolutionActionKeepBoth,
					Hunks:  []api.WorkerPromoteHunkResolution{{StartLine: 2, EndLine: 5, Content: "resolved"}},
				}},
			})
			overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		})
	}
}

func TestLiveMultiFilePartialResolutionPreservesShownHashes(t *testing.T) {
	f, task, w := claimReportFolder(t, "baseline")
	w.writeBytes("main.go", []byte("package worker\n"))
	w.writeBytes("before/child", []byte("worker child\n"))
	f.completeUnsealed(t, task)
	testutil.FailErr(t, "project main", os.WriteFile(filepath.Join(f.source, "main.go"), []byte("package project\n"), 0o644))
	testutil.FailErr(t, "project child", os.WriteFile(filepath.Join(f.source, "before", "child"), []byte("project child\n"), 0o644))

	svc := newMergeServiceForFixture(t, f)
	// First attempt shows both conflicts and records both hashes.
	_, err := svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{})
	overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())

	// Second attempt resolves only main.go — before/child still conflicts, and main.go's hash must not be wiped.
	_, err = svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{{
			Path:   "main.go",
			Action: api.WorkerPromoteResolutionActionKeepBoth,
			Hunks:  []api.WorkerPromoteHunkResolution{{StartLine: 1, EndLine: 1, Content: "package both"}},
		}},
	})
	overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())

	// Third attempt resolves both using hunks — main.go's shown hash was preserved so this succeeds.
	res, err := svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{
			{
				Path:   "main.go",
				Action: api.WorkerPromoteResolutionActionKeepBoth,
				Hunks:  []api.WorkerPromoteHunkResolution{{StartLine: 1, EndLine: 1, Content: "package both"}},
			},
			{
				Path:   "before/child",
				Action: api.WorkerPromoteResolutionActionKeepBoth,
				Hunks:  []api.WorkerPromoteHunkResolution{{StartLine: 1, EndLine: 1, Content: "both child"}},
			},
		},
	})
	testutil.FailErr(t, "land both files after partial resolution", err)
	if res.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("status = %v, want merged", res.Status)
	}
	assertFileHolds(t, filepath.Join(f.source, "main.go"), "package both\n")
	assertFileHolds(t, filepath.Join(f.source, "before", "child"), "both child\n")
}
