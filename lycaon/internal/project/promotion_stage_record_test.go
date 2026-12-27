package project

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

// TestRealMidFileInterruptionResumesCancelsAndPreservesUserFiles stops the real
// copy writer mid-file (after the first 32 KiB chunk of a 64 KiB file) and
// verifies save-again and cancel both with and without a user file in the copy.
func TestRealMidFileInterruptionResumesCancelsAndPreservesUserFiles(t *testing.T) {
	largeBody := bytes.Repeat([]byte("a"), 64*1024)
	for _, withUserFile := range []bool{false, true} {
		for _, doCancel := range []bool{false, true} {
			name := "save_again"
			if doCancel {
				name = "cancel"
			}
			if withUserFile {
				name += "/user_file"
			} else {
				name += "/unchanged"
			}
			t.Run(name, func(t *testing.T) {
				f, reg := newPromotionCrashFixture(t)
				testutil.FailErr(t, "write 64KiB draft file", os.WriteFile(filepath.Join(f.source, "large.bin"), largeBody, 0o600))
				var err error
				f.digest, err = workspace.TreeSHA256(t.Context(), f.source)
				testutil.FailErr(t, "rehash draft", err)

				engine := NewPromotionEngine(reg, nil)
				var stoppedAt int64
				engine.stageHooks = &stageTestHooks{
					afterChunk: func(rel string, written int64) error {
						if rel == "large.bin" && written < int64(len(largeBody)) {
							stoppedAt = written
							return errPromotionCrash
						}
						return nil
					},
				}
				if _, err := engine.Run(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
					t.Fatalf("mid-file run error = %v want crash", err)
				}
				if stoppedAt == 0 || stoppedAt >= int64(len(largeBody)) {
					t.Fatalf("expected mid-file stop, stoppedAt=%d total=%d", stoppedAt, len(largeBody))
				}

				stage, _ := promotionPaths(f.projectID, f.destination)
				if _, statErr := os.Lstat(filepath.Join(stage, "large.bin")); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("planned large.bin should not exist before completion: %v", statErr)
				}
				promoAfter, err := f.reopen(t).GetPromotion(t.Context(), f.projectID)
				testutil.FailErr(t, "read promotion after mid-file stop", err)
				stateAfter, err := loadStageState(promoAfter)
				testutil.FailErr(t, "read stage state after mid-file stop", err)
				info, statErr := os.Stat(filepath.Join(stage, stateAfter.TempName))
				testutil.FailErr(t, "stat temp partial file", statErr)
				if info.Size() != stoppedAt {
					t.Fatalf("partial temp file size = %d want %d", info.Size(), stoppedAt)
				}

				reg = f.reopen(t)
				if !withUserFile {
					got, getErr := reg.Get(t.Context(), f.projectID)
					testutil.FailErr(t, "get project after mid-file stop", getErr)
					if got.LeftoverDraft != "" {
						t.Fatalf("leftover draft = %q want empty for host-owned partial copy", got.LeftoverDraft)
					}
				}
				verifyStageAction(t, f, reg, stage, withUserFile, doCancel, false, nil)
			})
		}
	}
}

// TestDraftChangedAfterQueuedCopyResumesCancelsAndPreservesUserFiles verifies
// that editing, adding, and removing files in the draft after a partial or
// complete queued copy never traps the promotion, while a user file placed in
// the prepared copy is still preserved and named.
func TestDraftChangedAfterQueuedCopyResumesCancelsAndPreservesUserFiles(t *testing.T) {
	largeBody := bytes.Repeat([]byte("b"), 64*1024)
	for _, partial := range []bool{true, false} {
		for _, withUserFile := range []bool{false, true} {
			for _, doCancel := range []bool{false, true} {
				name := "complete"
				if partial {
					name = "partial"
				}
				if doCancel {
					name += "/cancel"
				} else {
					name += "/save_again"
				}
				if withUserFile {
					name += "/user_file"
				} else {
					name += "/unchanged"
				}
				t.Run(name, func(t *testing.T) {
					f, reg := newPromotionCrashFixture(t)
					testutil.FailErr(t, "write 64KiB draft file", os.WriteFile(filepath.Join(f.source, "large.bin"), largeBody, 0o600))
					if partial {
						engine := NewPromotionEngine(reg, nil)
						engine.stageHooks = &stageTestHooks{
							afterChunk: func(rel string, written int64) error {
								if rel == "large.bin" && written < int64(len(largeBody)) {
									return errPromotionCrash
								}
								return nil
							},
						}
						if _, err := engine.Run(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
							t.Fatalf("partial copy error = %v want crash", err)
						}
					} else {
						stopPromotionAt(t, f, reg, string(PromotionStaged), false)
					}

					// Mutate the draft: edit one file, add a new file, remove one file.
					testutil.FailErr(t, "edit draft file", os.WriteFile(filepath.Join(f.source, "idea.txt"), []byte("newer draft"), 0o600))
					testutil.FailErr(t, "add draft file", os.WriteFile(filepath.Join(f.source, "extra.txt"), []byte("added in draft"), 0o600))
					testutil.FailErr(t, "remove draft file", os.Remove(filepath.Join(f.source, "notes", "a.md")))
					var err error
					f.digest, err = workspace.TreeSHA256(t.Context(), f.source)
					testutil.FailErr(t, "rehash mutated draft", err)

					stage, _ := promotionPaths(f.projectID, f.destination)
					verifyStageAction(t, f, f.reopen(t), stage, withUserFile, doCancel, false, nil)
				})
			}
		}
	}
}

// TestFailedGitInitResumesCancelsAndGuardsGitDirectory verifies that a failed
// git init leaves no false LeftoverDraft, resumes or cancels cleanly when
// untouched, and preserves user files placed anywhere in StagePath including
// inside .git/.
func TestFailedGitInitResumesCancelsAndGuardsGitDirectory(t *testing.T) {
	for _, userFileRel := range []string{"", "user.txt", ".git/theirs.txt"} {
		for _, doCancel := range []bool{false, true} {
			name := "save_again"
			if doCancel {
				name = "cancel"
			}
			if userFileRel == "" {
				name += "/unchanged"
			} else {
				name += "/" + userFileRel
			}
			t.Run(name, func(t *testing.T) {
				f, reg := newPromotionCrashFixtureWithGit(t, true)
				failingInit := func(_ context.Context, path string) error {
					if err := os.MkdirAll(filepath.Join(path, ".git", "objects"), 0o700); err != nil {
						return err
					}
					if err := os.WriteFile(filepath.Join(path, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
						return err
					}
					return os.ErrPermission
				}
				if _, err := NewPromotionEngine(reg, failingInit).Run(t.Context(), f.projectID); !errors.Is(err, os.ErrPermission) {
					t.Fatalf("failed git init error = %v want permission error", err)
				}
				stage, _ := promotionPaths(f.projectID, f.destination)
				reg = f.reopen(t)

				// Before any user file is added, host-owned copy must NOT be reported as LeftoverDraft.
				got, err := reg.Get(t.Context(), f.projectID)
				testutil.FailErr(t, "get project after failed git init", err)
				if got.LeftoverDraft != "" {
					t.Fatalf("leftover draft = %q want empty after host-only failed git init", got.LeftoverDraft)
				}

				workingInit := func(_ context.Context, path string) error {
					return os.MkdirAll(filepath.Join(path, ".git", "objects"), 0o700)
				}
				if userFileRel == "" {
					verifyStageAction(t, f, reg, stage, false, doCancel, true, workingInit)
					return
				}
				userPath := filepath.Join(stage, filepath.FromSlash(userFileRel))
				testutil.FailErr(t, "create parent for user file", os.MkdirAll(filepath.Dir(userPath), 0o700))
				testutil.FailErr(t, "write user file", os.WriteFile(userPath, []byte("keep me"), 0o600))
				engine := NewPromotionEngine(reg, workingInit)
				if doCancel {
					if _, err := engine.Cancel(t.Context(), f.projectID); err == nil {
						t.Fatal("cancel deleted user file after failed git init")
					}
				} else {
					if _, err := engine.Run(t.Context(), f.projectID); err == nil {
						t.Fatal("run deleted user file after failed git init")
					}
				}
				got, err = reg.Get(t.Context(), f.projectID)
				testutil.FailErr(t, "get project after refused action", err)
				if got.LeftoverDraft != stage {
					t.Fatalf("leftover draft = %q want %q once removal was refused", got.LeftoverDraft, stage)
				}
				if data, readErr := os.ReadFile(userPath); readErr != nil || string(data) != "keep me" {
					t.Fatalf("user file at %q = %q err=%v", userPath, data, readErr)
				}
			})
		}
	}
}

// TestFailedStageFlushDoesNotReportHostCopyAsLeftover verifies Point 3: a
// failed flush during stage leaves no foreign files, so LeftoverDraft stays
// empty until a non-host file appears in StagePath.
func TestFailedStageFlushDoesNotReportHostCopyAsLeftover(t *testing.T) {
	f, reg := newPromotionCrashFixture(t)
	if _, err := f.run(t, reg, "flush all of copy", passes); !errors.Is(err, errFlush) {
		t.Fatalf("run error = %v want errFlush", err)
	}
	reg = f.reopen(t)
	got, err := reg.Get(t.Context(), f.projectID)
	testutil.FailErr(t, "get project after failed flush", err)
	if got.LeftoverDraft != "" {
		t.Fatalf("leftover draft = %q want empty after host-only failed flush", got.LeftoverDraft)
	}
	stage, _ := promotionPaths(f.projectID, f.destination)
	testutil.FailErr(t, "place user file in stage", os.WriteFile(filepath.Join(stage, "theirs.txt"), []byte("keep"), 0o600))
	if _, runErr := NewPromotionEngine(reg, nil).Run(t.Context(), f.projectID); runErr == nil {
		t.Fatal("run deleted user file placed after failed flush")
	}
	got, err = reg.Get(t.Context(), f.projectID)
	testutil.FailErr(t, "get project after refused run", err)
	if got.LeftoverDraft != stage {
		t.Fatalf("leftover draft = %q want %q once removal was refused", got.LeftoverDraft, stage)
	}
}

func verifyStageAction(
	t *testing.T,
	f *promotionCrashFixture,
	reg *SQLRegistry,
	stage string,
	withUserFile bool,
	doCancel bool,
	initGit bool,
	initGitFn func(context.Context, string) error,
) {
	t.Helper()
	userPath := filepath.Join(stage, "user.txt")
	if withUserFile {
		testutil.FailErr(t, "place user file in stage", os.WriteFile(userPath, []byte("keep me"), 0o600))
	}
	engine := NewPromotionEngine(reg, initGitFn)
	var p *Project
	var err error
	if doCancel {
		p, err = engine.Cancel(t.Context(), f.projectID)
	} else {
		p, err = engine.Run(t.Context(), f.projectID)
	}
	if !withUserFile {
		testutil.FailErr(t, "complete action on host-owned copy", err)
		if doCancel {
			assertCanceledDraft(t, f, reg)
		} else {
			if p.IsDraft || p.Promotion != nil {
				t.Fatalf("resumed project = %#v", p)
			}
			if !initGit {
				f.requireInstalled(t, p)
			}
		}
		return
	}
	if err == nil {
		t.Fatal("action deleted a user file placed in the prepared copy")
	}
	if data, readErr := os.ReadFile(userPath); readErr != nil || string(data) != "keep me" {
		t.Fatalf("user file = %q err=%v", data, readErr)
	}
	got, getErr := reg.Get(t.Context(), f.projectID)
	testutil.FailErr(t, "get project after refused action", getErr)
	if got.LeftoverDraft != stage {
		t.Fatalf("leftover draft = %q want %q", got.LeftoverDraft, stage)
	}
}

// TestPromotionCancelDoesNotBlockWriteTransactionOnDiskLookup verifies that
// recording a cancel or stop in SQLite never inspects project folders inside
// the write transaction: a hung disk lookup does not block other chats' DB
// writes, the cancel is durably saved across a restart, and LeftoverDraft is
// reported afterwards when the project is read outside any transaction.
func TestPromotionCancelDoesNotBlockWriteTransactionOnDiskLookup(t *testing.T) {
	f, reg := newPromotionCrashFixture(t)
	stopPromotionAt(t, f, reg, string(PromotionStaged), true)
	reg = f.reopen(t)

	other, err := reg.Create(t.Context(), CreateParams{Draft: true})
	testutil.FailErr(t, "create second project", err)

	stage, _ := promotionPaths(f.projectID, f.destination)
	testutil.FailErr(t, "add user file to stage", os.WriteFile(filepath.Join(stage, "theirs.txt"), []byte("keep"), 0o600))

	entered := make(chan struct{})
	unblock := make(chan struct{})
	reg.leftoverDraftFn = func(ctx context.Context, p *Project) (string, error) {
		if p.ID == f.projectID {
			select {
			case <-entered:
			default:
				close(entered)
			}
			<-unblock
		}
		return leftoverDraft(ctx, p)
	}

	// Start a read that blocks on the hung disk lookup outside any write tx.
	getDone := make(chan *Project, 1)
	getErrCh := make(chan error, 1)
	go func() {
		p, getErr := reg.Get(t.Context(), f.projectID)
		getErrCh <- getErr
		getDone <- p
	}()
	<-entered

	// Recording the cancel and stop must commit immediately without touching disk.
	updated, err := reg.RequestPromotionCancel(t.Context(), f.projectID)
	testutil.FailErr(t, "request cancel while disk lookup is hung", err)
	if !updated.CancelRequested {
		t.Fatal("expected cancel_requested to be recorded")
	}
	stopped, err := reg.RecordPromotionStop(t.Context(), f.projectID, PromotionStaged, PromotionRecoveryStepFailed)
	testutil.FailErr(t, "record stop while disk lookup is hung", err)
	if stopped.RecoveryCode != PromotionRecoveryStepFailed {
		t.Fatalf("recovery code = %q want %q", stopped.RecoveryCode, PromotionRecoveryStepFailed)
	}

	// Another chat/project can still write to the database without blocking.
	newName := "other chat still writes"
	patched, err := reg.Patch(t.Context(), other.ID, PatchParams{Name: &newName})
	testutil.FailErr(t, "write second project while disk lookup is hung", err)
	if patched.Name != newName {
		t.Fatalf("second project name = %q want %q", patched.Name, newName)
	}

	// Unblock the hung read before reopening the store, and confirm both the
	// cancel and the second project's write survived a restart and LeftoverDraft
	// is reported outside the transaction.
	close(unblock)
	testutil.FailErr(t, "unblocked get", <-getErrCh)
	<-getDone

	reopened := f.reopen(t)
	stored, err := reopened.GetPromotion(t.Context(), f.projectID)
	testutil.FailErr(t, "read promotion after restart", err)
	if !stored.CancelRequested || stored.RecoveryCode != PromotionRecoveryStepFailed {
		t.Fatalf("stored promotion after restart = %#v want cancel_requested=true step_failed", stored)
	}
	after, err := reopened.Get(t.Context(), f.projectID)
	testutil.FailErr(t, "read project after restart", err)
	if after.LeftoverDraft != stage {
		t.Fatalf("leftover draft after restart = %q want %q", after.LeftoverDraft, stage)
	}
	otherAfter, err := reopened.Get(t.Context(), other.ID)
	testutil.FailErr(t, "read second project after restart", err)
	if otherAfter.Name != newName {
		t.Fatalf("second project after restart = %q want %q", otherAfter.Name, newName)
	}
}

// TestStopRealWriterBetweenCreationAndRecord stops the real copy writer right
// after creating the prepared folder, a subfolder, a symlink, and an empty
// file (before any post-creation record), verifying both save-again and cancel
// recover cleanly without a question.
func TestStopRealWriterBetweenCreationAndRecord(t *testing.T) {
	points := []struct {
		name  string
		hooks func() *stageTestHooks
	}{
		{
			name: "prepared_folder",
			hooks: func() *stageTestHooks {
				return &stageTestHooks{onRootCreated: func(string) error { return errPromotionCrash }}
			},
		},
		{
			name: "subfolder",
			hooks: func() *stageTestHooks {
				return &stageTestHooks{onDir: func(rel string) error {
					if rel == "notes" {
						return errPromotionCrash
					}
					return nil
				}}
			},
		},
		{
			name: "symlink",
			hooks: func() *stageTestHooks {
				return &stageTestHooks{onSymlink: func(rel, _ string) error {
					if rel == "link.txt" {
						return errPromotionCrash
					}
					return nil
				}}
			},
		},
		{
			name: "file",
			hooks: func() *stageTestHooks {
				return &stageTestHooks{onFileCreated: func(rel string) error {
					if rel == "idea.txt" {
						return errPromotionCrash
					}
					return nil
				}}
			},
		},
	}

	for _, pt := range points {
		for _, doCancel := range []bool{false, true} {
			action := "save_again"
			if doCancel {
				action = "cancel"
			}
			t.Run(pt.name+"/"+action, func(t *testing.T) {
				f, reg := newPromotionCrashFixture(t)
				testutil.FailErr(t, "add symlink to draft", os.Symlink("idea.txt", filepath.Join(f.source, "link.txt")))
				var err error
				f.digest, err = workspace.TreeSHA256(t.Context(), f.source)
				testutil.FailErr(t, "rehash draft with symlink", err)

				engine := NewPromotionEngine(reg, nil)
				engine.stageHooks = pt.hooks()
				if _, err := engine.Run(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
					t.Fatalf("interrupted copy error = %v want crash", err)
				}

				next := NewPromotionEngine(f.reopen(t), nil)
				if doCancel {
					_, err := next.Cancel(t.Context(), f.projectID)
					testutil.FailErr(t, "cancel after interrupted creation", err)
					assertCanceledDraft(t, f, f.reopen(t))
				} else {
					p, err := next.Run(t.Context(), f.projectID)
					testutil.FailErr(t, "save again after interrupted creation", err)
					f.requireInstalled(t, p)
				}
			})
		}
	}
}

// TestStopRealRemovalHalfwayQueuedAndStaged interrupts the real removal of
// StagePath halfway (deleting part of StagePath before crashing) for both a
// queued copy and a staged copy, verifying save-again and cancel both finish
// cleanly.
func TestStopRealRemovalHalfwayQueuedAndStaged(t *testing.T) {
	halfRemove := func(path string) error {
		_ = os.RemoveAll(filepath.Join(path, "notes"))
		return errPromotionCrash
	}
	for _, staged := range []bool{false, true} {
		for _, doCancel := range []bool{false, true} {
			phase := "queued"
			if staged {
				phase = "staged"
			}
			action := "save_again"
			if doCancel {
				action = "cancel"
			}
			t.Run(phase+"/"+action, func(t *testing.T) {
				f, reg := newPromotionCrashFixture(t)
				if staged {
					stopPromotionAt(t, f, reg, string(PromotionStaged), true)
				} else {
					stopPromotionAt(t, f, reg, string(PromotionStaged), false)
				}

				engine := NewPromotionEngine(f.reopen(t), nil)
				engine.stageHooks = &stageTestHooks{removeTree: halfRemove}
				if staged {
					if _, err := engine.Cancel(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
						t.Fatalf("halfway staged cancel removal error = %v want crash", err)
					}
				} else {
					// In queued, interrupt removal during restage or cancel.
					if doCancel {
						if _, err := engine.Cancel(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
							t.Fatalf("halfway queued cancel removal error = %v want crash", err)
						}
					} else {
						if _, err := engine.Run(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
							t.Fatalf("halfway queued restage removal error = %v want crash", err)
						}
					}
				}

				next := NewPromotionEngine(f.reopen(t), nil)
				if doCancel || staged {
					// Staged cancel already persisted CancelRequested=true, so both
					// Run and Cancel complete the cancellation.
					var err error
					if doCancel {
						_, err = next.Cancel(t.Context(), f.projectID)
					} else {
						_, err = next.Run(t.Context(), f.projectID)
					}
					testutil.FailErr(t, "finish cancel after halfway removal", err)
					assertCanceledDraft(t, f, f.reopen(t))
					return
				}
				p, err := next.Run(t.Context(), f.projectID)
				testutil.FailErr(t, "save again after halfway queued removal", err)
				f.requireInstalled(t, p)
			})
		}
	}
}

// TestStageRecordWriteCostForTenThousandFiles verifies that staging a 10,000-file
// draft writes the planned manifest once plus O(1) small state updates rather
// than O(n) flushes / O(n^2) bytes.
func TestStageRecordWriteCostForTenThousandFiles(t *testing.T) {
	f, reg := newPromotionCrashFixture(t)
	const totalFiles = 10000
	for dirIdx := range 100 {
		sub := filepath.Join(f.source, fmt.Sprintf("d%02d", dirIdx))
		testutil.FailErr(t, "mkdir batch", os.MkdirAll(sub, 0o700))
		for fileIdx := range 100 {
			p := filepath.Join(sub, fmt.Sprintf("f%02d.txt", fileIdx))
			testutil.FailErr(t, "write file", os.WriteFile(p, []byte("x"), 0o600))
		}
	}
	promotion, err := reg.GetPromotion(t.Context(), f.projectID)
	testutil.FailErr(t, "get promotion", err)

	var writes int
	var totalBytes int
	engine := NewPromotionEngine(reg, nil)
	engine.stageHooks = &stageTestHooks{
		onRecordWrite: func(_ string, size int) {
			writes++
			totalBytes += size
		},
	}
	testutil.FailErr(t, "stage 10,000 files", engine.stage(t.Context(), promotion))
	t.Logf("10,000-file draft stage record: writes=%d total_bytes=%d", writes, totalBytes)
	if writes > 3 {
		t.Fatalf("stage record writes = %d want <= 3 (1 manifest + 2 state writes)", writes)
	}
	if totalBytes > 4*1024*1024 {
		t.Fatalf("stage record total_bytes = %d want linear O(n) (< 4 MiB for %d files)", totalBytes, totalFiles)
	}
}

// TestQueuedCancelRecoversAfterUnreadableStageState verifies B2: a single
// failed read of promotion-stage-state.json in queued does not overwrite the
// state file or mark RemovalRefused, so a subsequent readable cancel succeeds.
func TestQueuedCancelRecoversAfterUnreadableStageState(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root bypasses chmod 000")
	}
	f, reg := newPromotionCrashFixture(t)
	stopPromotionAt(t, f, reg, string(PromotionStaged), false)
	reg = f.reopen(t)

	promotion, err := reg.GetPromotion(t.Context(), f.projectID)
	testutil.FailErr(t, "get queued promotion", err)
	statePath := stageFilePath(promotion, stageStateFilename)
	testutil.FailErr(t, "make stage state unreadable", os.Chmod(statePath, 0o000))
	t.Cleanup(func() { _ = os.Chmod(statePath, 0o600) })

	if _, err := NewPromotionEngine(reg, nil).Cancel(t.Context(), f.projectID); err == nil {
		t.Fatal("cancel succeeded while stage state file was unreadable")
	}

	testutil.FailErr(t, "restore stage state permissions", os.Chmod(statePath, 0o600))
	state, err := loadStageState(promotion)
	testutil.FailErr(t, "load intact stage state", err)
	if state.StageID == "" || state.TempName == "" || state.RemovalRefused {
		t.Fatalf("stage state was corrupted by failed read: %#v", state)
	}

	_, err = NewPromotionEngine(f.reopen(t), nil).Cancel(t.Context(), f.projectID)
	testutil.FailErr(t, "readable cancel must succeed", err)
	assertCanceledDraft(t, f, f.reopen(t))
}

// TestQueuedCancelRecoversAfterCanceledContextDuringVerification verifies B2:
// context.Canceled during prepared-copy verification does not mark
// RemovalRefused or corrupt stage state, so a subsequent cancel succeeds.
func TestQueuedCancelRecoversAfterCanceledContextDuringVerification(t *testing.T) {
	f, reg := newPromotionCrashFixture(t)
	stopPromotionAt(t, f, reg, string(PromotionStaged), false)
	reg = f.reopen(t)

	promotion, err := reg.GetPromotion(t.Context(), f.projectID)
	testutil.FailErr(t, "get queued promotion", err)

	canceledCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	wrapped := &promotionWrites{
		Registry: reg,
		around: func(write string, done bool) error {
			if write == writeCancelRequested && done {
				cancel()
			}
			return nil
		},
	}
	if _, err := NewPromotionEngine(wrapped, nil).Cancel(canceledCtx, f.projectID); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled cancel error = %v want context.Canceled", err)
	}

	state, err := loadStageState(promotion)
	testutil.FailErr(t, "load stage state after canceled ctx", err)
	if state.StageID == "" || state.TempName == "" || state.RemovalRefused {
		t.Fatalf("stage state after canceled ctx = %#v want intact and RemovalRefused=false", state)
	}

	_, err = NewPromotionEngine(f.reopen(t), nil).Cancel(t.Context(), f.projectID)
	testutil.FailErr(t, "subsequent cancel must succeed", err)
	assertCanceledDraft(t, f, f.reopen(t))
}

// TestCopyFollowsPlanAndFailsImmediatelyWhenSourceChanges verifies B1: when
// SourcePath changes after the plan is written, CopyTreeExact fails immediately
// without copying unplanned entries, and both save-again and cancel recover.
func TestCopyFollowsPlanAndFailsImmediatelyWhenSourceChanges(t *testing.T) {
	for _, doCancel := range []bool{false, true} {
		name := "save_again"
		if doCancel {
			name = "cancel"
		}
		t.Run(name, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			engine := NewPromotionEngine(reg, nil)
			engine.stageHooks = &stageTestHooks{
				onRootCreated: func(string) error {
					if err := os.WriteFile(filepath.Join(f.source, "idea.txt"), []byte("changed after plan"), 0o600); err != nil {
						return err
					}
					return os.WriteFile(filepath.Join(f.source, "unplanned.txt"), []byte("new"), 0o600)
				},
			}
			if _, err := engine.Run(t.Context(), f.projectID); !errors.Is(err, workspace.ErrCopySourceChanged) {
				t.Fatalf("stage with mutated source error = %v want ErrCopySourceChanged", err)
			}
			stage, _ := promotionPaths(f.projectID, f.destination)
			if _, statErr := os.Lstat(filepath.Join(stage, "unplanned.txt")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("unplanned file was copied into stage: %v", statErr)
			}
			var err error
			f.digest, err = workspace.TreeSHA256(t.Context(), f.source)
			testutil.FailErr(t, "rehash updated draft", err)

			next := NewPromotionEngine(f.reopen(t), nil)
			if doCancel {
				_, err = next.Cancel(t.Context(), f.projectID)
				testutil.FailErr(t, "cancel after plan mismatch", err)
				assertCanceledDraft(t, f, f.reopen(t))
			} else {
				p, err := next.Run(t.Context(), f.projectID)
				testutil.FailErr(t, "save again after plan mismatch", err)
				f.requireInstalled(t, p)
			}
		})
	}
}

func TestEmptyDraftUnplannedFileIsNotCopiedAndRecovers(t *testing.T) {
	for _, doCancel := range []bool{false, true} {
		name := "save_again"
		if doCancel {
			name = "cancel"
		}
		t.Run(name, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			entries, err := os.ReadDir(f.source)
			testutil.FailErr(t, "list draft entries", err)
			for _, entry := range entries {
				testutil.FailErr(t, "remove draft entry", os.RemoveAll(filepath.Join(f.source, entry.Name())))
			}
			plan, _, _, err := workspace.PlanTreeExact(t.Context(), f.source)
			testutil.FailErr(t, "plan empty draft", err)
			if len(plan) != 0 {
				t.Fatalf("empty draft plan has %d entries, want 0", len(plan))
			}
			engine := NewPromotionEngine(reg, nil)
			engine.stageHooks = &stageTestHooks{
				onRootCreated: func(string) error {
					return os.WriteFile(filepath.Join(f.source, "appeared.txt"), []byte("after plan"), 0o600)
				},
			}
			if _, err := engine.Run(t.Context(), f.projectID); err == nil {
				t.Fatal("stage with file added to empty draft succeeded, want source-changed error")
			}
			stage, _ := promotionPaths(f.projectID, f.destination)
			if _, statErr := os.Lstat(filepath.Join(stage, "appeared.txt")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("unplanned file was copied into empty draft stage: %v", statErr)
			}
			f.digest, err = workspace.TreeSHA256(t.Context(), f.source)
			testutil.FailErr(t, "rehash updated draft", err)

			next := NewPromotionEngine(f.reopen(t), nil)
			if doCancel {
				_, err = next.Cancel(t.Context(), f.projectID)
				testutil.FailErr(t, "cancel after empty-draft change", err)
				assertCanceledDraft(t, f, f.reopen(t))
			} else {
				p, err := next.Run(t.Context(), f.projectID)
				testutil.FailErr(t, "save again after empty-draft change", err)
				f.requireInstalled(t, p)
			}
		})
	}
}

func TestMissingDraftPreservesPreparedCopyUntilRestored(t *testing.T) {
	for _, doCancel := range []bool{false, true} {
		name := "save_again"
		if doCancel {
			name = "cancel"
		}
		t.Run(name, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			// Stop right after the prepared copy is complete, before PromotionStaged is written.
			failing := &promotionWrites{
				Registry: reg,
				around: func(write string, done bool) error {
					if write == string(PromotionStaged) && !done {
						return errPromotionCrash
					}
					return nil
				},
			}
			engine := NewPromotionEngine(failing, nil)
			if _, err := engine.Run(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
				t.Fatalf("initial run error = %v want crash before staged", err)
			}
			stage, _ := promotionPaths(f.projectID, f.destination)
			movedSource := filepath.Join(t.TempDir(), "moved-draft")
			testutil.FailErr(t, "move draft away", os.Rename(f.source, movedSource))

			next := NewPromotionEngine(f.reopen(t), nil)
			if doCancel {
				if _, err := next.Cancel(t.Context(), f.projectID); err == nil {
					t.Fatal("cancel with missing draft succeeded, want error preserving prepared copy")
				}
			} else {
				if _, err := next.Run(t.Context(), f.projectID); err == nil {
					t.Fatal("save with missing draft succeeded, want error preserving prepared copy")
				}
			}
			gotDigest, err := workspace.TreeSHA256(t.Context(), stage)
			testutil.FailErr(t, "hash preserved prepared copy", err)
			if gotDigest != f.digest {
				t.Fatalf("preserved prepared copy digest = %q want %q", gotDigest, f.digest)
			}
			if _, err := f.reopen(t).GetPromotion(t.Context(), f.projectID); err != nil {
				t.Fatalf("promotion row disappeared while draft was missing: %v", err)
			}

			// Restore the draft folder and verify both save and cancel now finish.
			testutil.FailErr(t, "restore draft", os.Rename(movedSource, f.source))
			after := NewPromotionEngine(f.reopen(t), nil)
			if doCancel {
				_, err = after.Cancel(t.Context(), f.projectID)
				testutil.FailErr(t, "cancel after restoring draft", err)
				assertCanceledDraft(t, f, f.reopen(t))
			} else {
				p, err := after.Run(t.Context(), f.projectID)
				testutil.FailErr(t, "save after restoring draft", err)
				f.requireInstalled(t, p)
			}
		})
	}
}

func TestRequireChosenFolderRestoredWithoutIdentityRequiresEmptyDir(t *testing.T) {
	nonEmpty := t.TempDir()
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(nonEmpty, "keep.txt"), []byte("data"), 0o600))
	if err := requireChosenFolderRestored(&Promotion{DestinationPath: nonEmpty}); err == nil {
		t.Fatal("non-empty folder without identity was accepted as restored")
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if err := requireChosenFolderRestored(&Promotion{DestinationPath: missing}); err == nil {
		t.Fatal("missing folder without identity was accepted as restored")
	}
	empty := t.TempDir()
	testutil.FailErr(t, "empty folder without identity", requireChosenFolderRestored(&Promotion{DestinationPath: empty}))
}

func TestPreparedCopyTempNameMatrixWithForeignAndDoubleStops(t *testing.T) {
	largeBody := bytes.Repeat([]byte("z"), 64*1024)
	for _, stopKind := range []string{"mid_file", "git_init", "removal", "double_stop"} {
		for _, withForeign := range []bool{false, true} {
			for _, doCancel := range []bool{false, true} {
				name := stopKind
				if withForeign {
					name += "/foreign"
				} else {
					name += "/clean"
				}
				if doCancel {
					name += "/cancel"
				} else {
					name += "/save_again"
				}
				t.Run(name, func(t *testing.T) {
					f, reg := newPromotionCrashFixture(t)
					testutil.FailErr(t, "write 64KiB draft file", os.WriteFile(filepath.Join(f.source, "large.bin"), largeBody, 0o600))
					var err error
					f.digest, err = workspace.TreeSHA256(t.Context(), f.source)
					testutil.FailErr(t, "rehash draft", err)

					initGit := stopKind == "git_init"
					if initGit {
						_, err = reg.CancelPromotion(t.Context(), f.projectID)
						testutil.FailErr(t, "cancel queued promotion before recreating with initGit", err)
						_, err = reg.CreatePromotion(t.Context(), f.projectID, f.destination, true)
						testutil.FailErr(t, "create initGit promotion", err)
					}

					stage, _ := promotionPaths(f.projectID, f.destination)
					var initGitFn func(context.Context, string) error
					if initGit {
						initGitFn = func(_ context.Context, path string) error {
							testutil.FailErr(t, "create temp .git", os.MkdirAll(filepath.Join(path, ".git"), 0o700))
							return errPromotionCrash
						}
					}

					engine := NewPromotionEngine(reg, initGitFn)
					switch stopKind {
					case "mid_file", "double_stop":
						engine.stageHooks = &stageTestHooks{
							afterChunk: func(rel string, written int64) error {
								if rel == "large.bin" && written < int64(len(largeBody)) {
									return errPromotionCrash
								}
								return nil
							},
						}
					case "removal":
						// Stop before staged, then stop during removal.
						engine = NewPromotionEngine(&promotionWrites{
							Registry: reg,
							around: func(write string, done bool) error {
								if write == string(PromotionStaged) && !done {
									return errPromotionCrash
								}
								return nil
							},
						}, nil)
					}
					if _, err := engine.Run(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
						t.Fatalf("first stop error = %v want crash", err)
					}

					if stopKind == "removal" || stopKind == "double_stop" {
						// Stop after recording the removal list and before the first unlink.
						second := NewPromotionEngine(f.reopen(t), nil)
						second.stageHooks = &stageTestHooks{
							removeTree: func(string) error { return errPromotionCrash },
						}
						if _, err := second.Cancel(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
							t.Fatalf("removal stop error = %v want crash", err)
						}
					}

					var foreignPath string
					if withForeign {
						switch stopKind {
						case "mid_file", "double_stop":
							// Shorter user content placed directly at the planned name must be preserved as foreign!
							foreignPath = filepath.Join(stage, "large.bin")
							testutil.FailErr(t, "write foreign shorter file at planned name", os.WriteFile(foreignPath, []byte("user shorter"), 0o600))
						case "git_init":
							// Foreign file placed under .git before git init finished must be preserved!
							foreignPath = filepath.Join(stage, ".git", "user-note.txt")
							testutil.FailErr(t, "mkdir .git", os.MkdirAll(filepath.Dir(foreignPath), 0o700))
							testutil.FailErr(t, "write foreign .git file", os.WriteFile(foreignPath, []byte("user git note"), 0o600))
						default:
							foreignPath = filepath.Join(stage, "foreign.txt")
							testutil.FailErr(t, "write foreign file", os.WriteFile(foreignPath, []byte("user"), 0o600))
						}
					}

					var nextInitGit func(context.Context, string) error
					if initGit {
						nextInitGit = func(_ context.Context, path string) error {
							return os.MkdirAll(filepath.Join(path, ".git"), 0o700)
						}
					}
					next := NewPromotionEngine(f.reopen(t), nextInitGit)
					if withForeign {
						if doCancel {
							if _, err := next.Cancel(t.Context(), f.projectID); err == nil {
								t.Fatal("cancel deleted foreign file, want refusal")
							}
						} else {
							if _, err := next.Run(t.Context(), f.projectID); err == nil {
								t.Fatal("save deleted foreign file, want refusal")
							}
						}
						if _, statErr := os.Lstat(foreignPath); statErr != nil {
							t.Fatalf("foreign file %s was lost: %v", foreignPath, statErr)
						}
						return
					}

					// Clean case: everything finishes by itself!
					if doCancel || stopKind == "removal" || stopKind == "double_stop" {
						// Note: removal/double_stop already set CancelRequested=true, so Run also cancels.
						if doCancel {
							_, err = next.Cancel(t.Context(), f.projectID)
						} else {
							_, err = next.Run(t.Context(), f.projectID)
						}
						testutil.FailErr(t, "clean finish after stop", err)
						assertCanceledDraft(t, f, f.reopen(t))
					} else {
						p, err := next.Run(t.Context(), f.projectID)
						testutil.FailErr(t, "clean save after stop", err)
						if initGit {
							if p.IsDraft || p.Promotion != nil {
								t.Fatalf("saved initGit project = %#v", p)
							}
							if _, statErr := os.Stat(filepath.Join(f.destination, ".git")); statErr != nil {
								t.Fatalf("installed .git missing: %v", statErr)
							}
						} else {
							f.requireInstalled(t, p)
						}
					}
				})
			}
		}
	}
}

func TestInitGitOnDraftWithExistingGitSucceedsWithoutConflict(t *testing.T) {
	f, reg := newPromotionCrashFixture(t)
	existingGit := filepath.Join(f.source, ".git")
	testutil.FailErr(t, "create existing .git", os.MkdirAll(existingGit, 0o700))
	testutil.FailErr(t, "write existing HEAD", os.WriteFile(filepath.Join(existingGit, "HEAD"), []byte("ref: refs/heads/custom\n"), 0o600))
	var err error
	f.digest, err = workspace.TreeSHA256(t.Context(), f.source)
	testutil.FailErr(t, "rehash draft with .git", err)

	_, err = reg.CancelPromotion(t.Context(), f.projectID)
	testutil.FailErr(t, "cancel default promotion", err)
	_, err = reg.CreatePromotion(t.Context(), f.projectID, f.destination, true)
	testutil.FailErr(t, "create initGit promotion", err)

	initCalled := false
	engine := NewPromotionEngine(reg, func(context.Context, string) error {
		initCalled = true
		return nil
	})
	p, err := engine.Run(t.Context(), f.projectID)
	testutil.FailErr(t, "save draft with existing .git", err)
	if initCalled {
		t.Fatal("initGit was called even though draft already had .git")
	}
	f.requireInstalled(t, p)
	gotHead, err := os.ReadFile(filepath.Join(f.destination, ".git", "HEAD"))
	testutil.FailErr(t, "read installed .git/HEAD", err)
	if string(gotHead) != "ref: refs/heads/custom\n" {
		t.Fatalf("installed .git/HEAD = %q want existing HEAD", gotHead)
	}
}

func TestPlannedNameOccupantBeforeRenameIsPreserved(t *testing.T) {
	t.Run("regular_file", func(t *testing.T) {
		f, reg := newPromotionCrashFixture(t)
		stage, _ := promotionPaths(f.projectID, f.destination)
		occupant := filepath.Join(stage, "idea.txt")
		wroteOccupant := false
		engine := NewPromotionEngine(reg, nil)
		engine.stageHooks = &stageTestHooks{
			afterChunk: func(rel string, _ int64) error {
				if rel == "idea.txt" && !wroteOccupant {
					wroteOccupant = true
					return os.WriteFile(occupant, []byte("person file"), 0o600)
				}
				return nil
			},
		}
		if _, err := engine.Run(t.Context(), f.projectID); err == nil {
			t.Fatal("save succeeded despite occupant at planned name, want error")
		}
		got, err := os.ReadFile(occupant)
		testutil.FailErr(t, "read preserved occupant", err)
		if string(got) != "person file" {
			t.Fatalf("occupant content = %q want %q", got, "person file")
		}
		if _, err := NewPromotionEngine(f.reopen(t), nil).Cancel(t.Context(), f.projectID); err == nil {
			t.Fatal("cancel deleted occupant at planned name, want refusal")
		}
		if got, err = os.ReadFile(occupant); err != nil || string(got) != "person file" {
			t.Fatalf("occupant after refused cancel = %q err=%v", got, err)
		}
	})

	t.Run("git_dir", func(t *testing.T) {
		f, reg := newPromotionCrashFixture(t)
		_, err := reg.CancelPromotion(t.Context(), f.projectID)
		testutil.FailErr(t, "cancel default promotion", err)
		_, err = reg.CreatePromotion(t.Context(), f.projectID, f.destination, true)
		testutil.FailErr(t, "create initGit promotion", err)

		stage, _ := promotionPaths(f.projectID, f.destination)
		occupantGit := filepath.Join(stage, ".git")
		engine := NewPromotionEngine(reg, func(_ context.Context, tempDir string) error {
			testutil.FailErr(t, "create temp .git", os.MkdirAll(filepath.Join(tempDir, ".git"), 0o700))
			testutil.FailErr(t, "write temp .git/HEAD", os.WriteFile(filepath.Join(tempDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600))
			// An empty .git directory appears in stage before the final rename.
			return os.Mkdir(occupantGit, 0o700)
		})
		if _, err := engine.Run(t.Context(), f.projectID); err == nil {
			t.Fatal("save replaced an existing empty .git directory, want error")
		}
		info, err := os.Lstat(occupantGit)
		testutil.FailErr(t, "stat preserved .git", err)
		if !info.IsDir() {
			t.Fatalf("preserved .git is not a directory")
		}
		entries, err := os.ReadDir(occupantGit)
		testutil.FailErr(t, "read preserved .git", err)
		if len(entries) != 0 {
			t.Fatalf("preserved empty .git was replaced with %d entries", len(entries))
		}
	})
}

func TestStageDetectsPreparedCopyCorruptionDuringGitInit(t *testing.T) {
	for _, kind := range []string{"removes_copied_file", "modifies_copied_file", "changes_root_mode"} {
		t.Run(kind, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			_, err := reg.CancelPromotion(t.Context(), f.projectID)
			testutil.FailErr(t, "cancel default promotion", err)
			_, err = reg.CreatePromotion(t.Context(), f.projectID, f.destination, true)
			testutil.FailErr(t, "create initGit promotion", err)

			stage, _ := promotionPaths(f.projectID, f.destination)
			corruptInit := func(_ context.Context, tempDir string) error {
				testutil.FailErr(t, "create temp .git", os.MkdirAll(filepath.Join(tempDir, ".git"), 0o700))
				testutil.FailErr(t, "write temp .git/HEAD", os.WriteFile(filepath.Join(tempDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600))
				copied := filepath.Join(stage, "idea.txt")
				switch kind {
				case "removes_copied_file":
					return os.Remove(copied)
				case "changes_root_mode":
					info, statErr := os.Stat(stage)
					if statErr != nil {
						return statErr
					}
					return os.Chmod(stage, info.Mode().Perm()^0o050)
				default:
					return os.WriteFile(copied, []byte("corrupted during git init"), 0o600)
				}
			}
			if _, err := NewPromotionEngine(reg, corruptInit).Run(t.Context(), f.projectID); !errors.Is(err, errPreparedCopyChanged) {
				t.Fatalf("run with %s error = %v want errPreparedCopyChanged", kind, err)
			}
			// Draft must remain whole and promotion must stay queued (not staged or committed).
			draftDigest, err := workspace.TreeSHA256(t.Context(), f.source)
			testutil.FailErr(t, "hash draft after corruption", err)
			if draftDigest != f.digest {
				t.Fatalf("draft digest = %q want %q", draftDigest, f.digest)
			}
			promo, err := f.reopen(t).GetPromotion(t.Context(), f.projectID)
			testutil.FailErr(t, "read promotion after corruption", err)
			if promo.Phase != PromotionQueued {
				t.Fatalf("promotion phase = %q want queued", promo.Phase)
			}

			if kind == "modifies_copied_file" {
				// Modified prepared copy is preserved until moved aside.
				testutil.FailErr(t, "move modified copy aside", os.Rename(stage, filepath.Join(t.TempDir(), "aside")))
			}
			cleanInit := func(_ context.Context, tempDir string) error {
				testutil.FailErr(t, "create temp .git", os.MkdirAll(filepath.Join(tempDir, ".git"), 0o700))
				return os.WriteFile(filepath.Join(tempDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600)
			}
			p, err := NewPromotionEngine(f.reopen(t), cleanInit).Run(t.Context(), f.projectID)
			testutil.FailErr(t, "second try after "+kind, err)
			if p.IsDraft || p.Promotion != nil {
				t.Fatalf("saved project = %#v", p)
			}
			got, err := os.ReadFile(filepath.Join(f.destination, "idea.txt"))
			testutil.FailErr(t, "read installed idea.txt", err)
			if string(got) != "idea" {
				t.Fatalf("installed idea.txt = %q want %q", got, "idea")
			}
		})
	}
}

func TestPreparedCopyPreservesUserFolderNamedLikeStageTemp(t *testing.T) {
	largeBody := bytes.Repeat([]byte("m"), 64*1024)
	for _, initGit := range []bool{false, true} {
		for _, location := range []string{"top_level", "nested"} {
			for _, recovery := range []string{"cancel", "resume", "double_stop_stage", "double_stop_removal"} {
				name := fmt.Sprintf("init_git=%t/%s/%s", initGit, location, recovery)
				t.Run(name, func(t *testing.T) {
					f, reg := newPromotionCrashFixture(t)
					testutil.FailErr(t, "mkdir planned folder", os.MkdirAll(filepath.Join(f.source, "a-notes"), 0o700))
					testutil.FailErr(t, "write planned subfolder file", os.WriteFile(filepath.Join(f.source, "a-notes", "keep.txt"), []byte("keep"), 0o600))
					testutil.FailErr(t, "write 64KiB draft file", os.WriteFile(filepath.Join(f.source, "large.bin"), largeBody, 0o600))
					var err error
					f.digest, err = workspace.TreeSHA256(t.Context(), f.source)
					testutil.FailErr(t, "rehash draft", err)

					if initGit {
						_, err = reg.CancelPromotion(t.Context(), f.projectID)
						testutil.FailErr(t, "cancel default promotion", err)
						_, err = reg.CreatePromotion(t.Context(), f.projectID, f.destination, true)
						testutil.FailErr(t, "create initGit promotion", err)
					}

					stage, _ := promotionPaths(f.projectID, f.destination)
					newCrashingEngine := func(r Registry) *PromotionEngine {
						if initGit {
							return NewPromotionEngine(r, func(_ context.Context, tempDir string) error {
								testutil.FailErr(t, "create temp .git", os.MkdirAll(filepath.Join(tempDir, ".git"), 0o700))
								return errPromotionCrash
							})
						}
						eng := NewPromotionEngine(r, nil)
						eng.stageHooks = &stageTestHooks{
							afterChunk: func(rel string, written int64) error {
								if rel == "large.bin" && written < int64(len(largeBody)) {
									return errPromotionCrash
								}
								return nil
							},
						}
						return eng
					}

					if _, err := newCrashingEngine(reg).Run(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
						t.Fatalf("first stop error = %v want crash", err)
					}

					switch recovery {
					case "double_stop_stage":
						if _, err := newCrashingEngine(f.reopen(t)).Run(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
							t.Fatalf("second stage stop error = %v want crash", err)
						}
					case "double_stop_removal":
						second := NewPromotionEngine(f.reopen(t), nil)
						second.stageHooks = &stageTestHooks{
							removeTree: func(string) error { return errPromotionCrash },
						}
						if _, err := second.Cancel(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
							t.Fatalf("removal stop error = %v want crash", err)
						}
					}

					promo, err := f.reopen(t).GetPromotion(t.Context(), f.projectID)
					testutil.FailErr(t, "load promotion", err)
					state, err := loadStageState(promo)
					testutil.FailErr(t, "load stage state", err)
					if state.TempName == "" {
						t.Fatal("stage state missing TempName")
					}

					userDir := filepath.Join(stage, state.TempName)
					if location == "nested" {
						userDir = filepath.Join(stage, "a-notes", state.TempName)
					}
					if info, statErr := os.Lstat(userDir); statErr == nil && !info.IsDir() {
						testutil.FailErr(t, "replace partial temp file with user folder", os.Remove(userDir))
					}
					testutil.FailErr(t, "create user folder named like stage temp", os.MkdirAll(userDir, 0o700))
					userFile := filepath.Join(userDir, "user.txt")
					wantData := []byte("important user data")
					testutil.FailErr(t, "write user file", os.WriteFile(userFile, wantData, 0o600))

					var nextInitGit func(context.Context, string) error
					if initGit {
						nextInitGit = func(_ context.Context, path string) error {
							return os.MkdirAll(filepath.Join(path, ".git"), 0o700)
						}
					}
					next := NewPromotionEngine(f.reopen(t), nextInitGit)
					if recovery == "resume" {
						_, err = next.Run(t.Context(), f.projectID)
					} else {
						_, err = next.Cancel(t.Context(), f.projectID)
					}
					if !errors.Is(err, errPreparedCopyChanged) {
						t.Fatalf("recovery (%s) error = %v want errPreparedCopyChanged", recovery, err)
					}
					gotData, readErr := os.ReadFile(userFile)
					testutil.FailErr(t, "read preserved user file", readErr)
					if !bytes.Equal(gotData, wantData) {
						t.Fatalf("preserved user file = %q want %q", gotData, wantData)
					}
				})
			}
		}
	}
}

func TestPreparedCopyStageTempBoundaries(t *testing.T) {
	largeBody := bytes.Repeat([]byte("b"), 64*1024)
	t.Run("planned_subfolder_regular_temp_file_allowed", func(t *testing.T) {
		f, reg := newPromotionCrashFixture(t)
		testutil.FailErr(t, "mkdir planned folder", os.MkdirAll(filepath.Join(f.source, "sub"), 0o700))
		testutil.FailErr(t, "write 64KiB subfolder file", os.WriteFile(filepath.Join(f.source, "sub", "large.bin"), largeBody, 0o600))
		var err error
		f.digest, err = workspace.TreeSHA256(t.Context(), f.source)
		testutil.FailErr(t, "rehash draft", err)

		eng := NewPromotionEngine(reg, nil)
		eng.stageHooks = &stageTestHooks{
			afterChunk: func(rel string, written int64) error {
				if rel == "sub/large.bin" && written < int64(len(largeBody)) {
					return errPromotionCrash
				}
				return nil
			},
		}
		if _, err := eng.Run(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
			t.Fatalf("first stop error = %v want crash", err)
		}
		_, err = NewPromotionEngine(f.reopen(t), nil).Cancel(t.Context(), f.projectID)
		testutil.FailErr(t, "cancel after planned subfolder partial temp file", err)
		assertCanceledDraft(t, f, f.reopen(t))
	})

	t.Run("empty_top_level_temp_dir_rejected_without_init_git", func(t *testing.T) {
		f, reg := newPromotionCrashFixture(t)
		testutil.FailErr(t, "write 64KiB draft file", os.WriteFile(filepath.Join(f.source, "large.bin"), largeBody, 0o600))
		var err error
		f.digest, err = workspace.TreeSHA256(t.Context(), f.source)
		testutil.FailErr(t, "rehash draft", err)

		eng := NewPromotionEngine(reg, nil)
		eng.stageHooks = &stageTestHooks{
			afterChunk: func(rel string, written int64) error {
				if rel == "large.bin" && written < int64(len(largeBody)) {
					return errPromotionCrash
				}
				return nil
			},
		}
		if _, err := eng.Run(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
			t.Fatalf("first stop error = %v want crash", err)
		}
		stage, _ := promotionPaths(f.projectID, f.destination)
		promo, err := f.reopen(t).GetPromotion(t.Context(), f.projectID)
		testutil.FailErr(t, "load promotion", err)
		state, err := loadStageState(promo)
		testutil.FailErr(t, "load stage state", err)

		tempPath := filepath.Join(stage, state.TempName)
		testutil.FailErr(t, "remove partial temp file", os.Remove(tempPath))
		testutil.FailErr(t, "create empty temp dir", os.Mkdir(tempPath, 0o700))

		if _, err := NewPromotionEngine(f.reopen(t), nil).Cancel(t.Context(), f.projectID); !errors.Is(err, errPreparedCopyChanged) {
			t.Fatalf("cancel with empty temp dir (initGit=false) error = %v want errPreparedCopyChanged", err)
		}
	})

	t.Run("second_temp_file_in_empty_planned_folder_preserves_both_files", func(t *testing.T) {
		f, reg := newPromotionCrashFixture(t)
		testutil.FailErr(t, "mkdir empty planned folder", os.MkdirAll(filepath.Join(f.source, "a-empty"), 0o700))
		testutil.FailErr(t, "write 64KiB top-level file", os.WriteFile(filepath.Join(f.source, "large.bin"), largeBody, 0o600))
		var err error
		f.digest, err = workspace.TreeSHA256(t.Context(), f.source)
		testutil.FailErr(t, "rehash draft", err)

		eng := NewPromotionEngine(reg, nil)
		eng.stageHooks = &stageTestHooks{
			afterChunk: func(rel string, written int64) error {
				if rel == "large.bin" && written < int64(len(largeBody)) {
					return errPromotionCrash
				}
				return nil
			},
		}
		if _, err := eng.Run(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
			t.Fatalf("first stop error = %v want crash", err)
		}
		stage, _ := promotionPaths(f.projectID, f.destination)
		promo, err := f.reopen(t).GetPromotion(t.Context(), f.projectID)
		testutil.FailErr(t, "load promotion", err)
		state, err := loadStageState(promo)
		testutil.FailErr(t, "load stage state", err)

		topTemp := filepath.Join(stage, state.TempName)
		extraTemp := filepath.Join(stage, "a-empty", state.TempName)
		wantExtra := []byte("user file in empty planned folder")
		testutil.FailErr(t, "write extra file with temp name", os.WriteFile(extraTemp, wantExtra, 0o600))

		if _, err := NewPromotionEngine(f.reopen(t), nil).Cancel(t.Context(), f.projectID); !errors.Is(err, errPreparedCopyChanged) {
			t.Fatalf("cancel with second temp file error = %v want errPreparedCopyChanged", err)
		}
		if _, statErr := os.Lstat(topTemp); statErr != nil {
			t.Fatalf("top-level temp file was lost: %v", statErr)
		}
		gotExtra, readErr := os.ReadFile(extraTemp)
		testutil.FailErr(t, "read preserved extra file", readErr)
		if !bytes.Equal(gotExtra, wantExtra) {
			t.Fatalf("preserved extra file = %q want %q", gotExtra, wantExtra)
		}
	})

	t.Run("temp_file_tracks_first_missing_planned_file_at_each_step", func(t *testing.T) {
		for _, step := range []string{"first_file", "second_file", "all_files_present"} {
			t.Run(step, func(t *testing.T) {
				f, reg := newPromotionCrashFixture(t)
				testutil.FailErr(t, "mkdir planned folder", os.MkdirAll(filepath.Join(f.source, "z-sub"), 0o700))
				testutil.FailErr(t, "write top-level file", os.WriteFile(filepath.Join(f.source, "large.bin"), largeBody, 0o600))
				testutil.FailErr(t, "write subfolder file", os.WriteFile(filepath.Join(f.source, "z-sub", "second.bin"), largeBody, 0o600))
				var err error
				f.digest, err = workspace.TreeSHA256(t.Context(), f.source)
				testutil.FailErr(t, "rehash draft", err)

				var eng *PromotionEngine
				switch step {
				case "first_file":
					eng = NewPromotionEngine(reg, nil)
					eng.stageHooks = &stageTestHooks{
						afterChunk: func(rel string, written int64) error {
							if rel == "large.bin" && written < int64(len(largeBody)) {
								return errPromotionCrash
							}
							return nil
						},
					}
				case "second_file":
					eng = NewPromotionEngine(reg, nil)
					eng.stageHooks = &stageTestHooks{
						afterChunk: func(rel string, written int64) error {
							if rel == "z-sub/second.bin" && written < int64(len(largeBody)) {
								return errPromotionCrash
							}
							return nil
						},
					}
				case "all_files_present":
					eng = NewPromotionEngine(&promotionWrites{
						Registry: reg,
						around: func(write string, done bool) error {
							if write == string(PromotionStaged) && !done {
								return errPromotionCrash
							}
							return nil
						},
					}, nil)
				}
				if _, err := eng.Run(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
					t.Fatalf("stop at %s error = %v want crash", step, err)
				}

				stage, _ := promotionPaths(f.projectID, f.destination)
				promo, err := f.reopen(t).GetPromotion(t.Context(), f.projectID)
				testutil.FailErr(t, "load promotion", err)
				state, err := loadStageState(promo)
				testutil.FailErr(t, "load stage state", err)

				var wrongPath string
				switch step {
				case "first_file":
					tree, inspectErr := inspectPromotionTree(t.Context(), stage)
					testutil.FailErr(t, "inspect tree", inspectErr)
					testutil.FailErr(t, "right temp place accepted at first_file", tree.verifyRemoval(promo))
					testutil.FailErr(t, "mkdir z-sub for wrong temp check", os.MkdirAll(filepath.Join(stage, "z-sub"), 0o700))
					wrongPath = filepath.Join(stage, "z-sub", state.TempName)
				case "second_file":
					tree, inspectErr := inspectPromotionTree(t.Context(), stage)
					testutil.FailErr(t, "inspect tree", inspectErr)
					testutil.FailErr(t, "right temp place accepted at second_file", tree.verifyRemoval(promo))
					wrongPath = filepath.Join(stage, state.TempName)
				case "all_files_present":
					wrongPath = filepath.Join(stage, state.TempName)
				}
				testutil.FailErr(t, "write wrong-place temp file", os.WriteFile(wrongPath, []byte("wrong place"), 0o600))
				if _, err := NewPromotionEngine(f.reopen(t), nil).Cancel(t.Context(), f.projectID); !errors.Is(err, errPreparedCopyChanged) {
					t.Fatalf("cancel with wrong-place temp file at %s error = %v want errPreparedCopyChanged", step, err)
				}
				if _, statErr := os.Lstat(wrongPath); statErr != nil {
					t.Fatalf("wrong-place temp file at %s was lost: %v", step, statErr)
				}
			})
		}
	})
}
