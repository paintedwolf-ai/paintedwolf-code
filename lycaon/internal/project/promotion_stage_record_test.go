package project

import (
	"bytes"
	"context"
	"errors"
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
				engine.copyAfterChunk = func(rel string, written int64) error {
					if rel == "large.bin" && written < int64(len(largeBody)) {
						stoppedAt = written
						return errPromotionCrash
					}
					return nil
				}
				if _, err := engine.Run(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
					t.Fatalf("mid-file run error = %v want crash", err)
				}
				if stoppedAt == 0 || stoppedAt >= int64(len(largeBody)) {
					t.Fatalf("expected mid-file stop, stoppedAt=%d total=%d", stoppedAt, len(largeBody))
				}

				stage, _ := promotionPaths(f.projectID, f.destination)
				info, statErr := os.Stat(filepath.Join(stage, "large.bin"))
				testutil.FailErr(t, "stat partial file", statErr)
				if info.Size() != stoppedAt {
					t.Fatalf("partial file size = %d want %d", info.Size(), stoppedAt)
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
						engine.copyAfterChunk = func(rel string, written int64) error {
							if rel == "large.bin" && written < int64(len(largeBody)) {
								return errPromotionCrash
							}
							return nil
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
				testutil.FailErr(t, "write user file", os.WriteFile(userPath, []byte("keep me"), 0o600))
				got, err = reg.Get(t.Context(), f.projectID)
				testutil.FailErr(t, "get project with user file", err)
				if got.LeftoverDraft != stage {
					t.Fatalf("leftover draft = %q want %q once user file exists", got.LeftoverDraft, stage)
				}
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
	got, err = reg.Get(t.Context(), f.projectID)
	testutil.FailErr(t, "get project with user file", err)
	if got.LeftoverDraft != stage {
		t.Fatalf("leftover draft = %q want %q once user file exists", got.LeftoverDraft, stage)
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
