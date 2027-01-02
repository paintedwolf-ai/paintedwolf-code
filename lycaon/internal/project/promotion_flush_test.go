package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// orderedFiles records the steps of a save on the disk, and fails the one named
// by failing.
type orderedFiles struct {
	diskPromotionFiles
	f       *promotionCrashFixture
	steps   *[]string
	failing string
}

var errFlush = errors.New("disk is gone")

func (o orderedFiles) step(verb, path string) error {
	stage, reservation := promotionPaths(o.f.projectID, o.f.destination)
	name := "?" + path
	switch {
	case SamePath(path, stage):
		name = "copy"
	case SamePath(path, o.f.destination), SamePath(path, reservation):
		name = "chosen folder"
	case SamePath(path, filepath.Dir(o.f.destination)):
		name = "parent"
	case SamePath(path, o.f.source):
		name = "draft"
	}
	step := verb + " " + name
	*o.steps = append(*o.steps, step)
	if step == o.failing {
		return errFlush
	}
	return nil
}

func (o orderedFiles) FlushTree(ctx context.Context, path string) error {
	if err := o.step("flush all of", path); err != nil {
		return err
	}
	return diskPromotionFiles{}.FlushTree(ctx, path)
}

func (o orderedFiles) FlushFolder(path string) error {
	if err := o.step("flush names in", path); err != nil {
		return err
	}
	return diskPromotionFiles{}.FlushFolder(path)
}

func (o orderedFiles) RenameGuarded(from, to, identity string) error {
	if err := o.step("move", from); err != nil {
		return err
	}
	return diskPromotionFiles{}.RenameGuarded(from, to, identity)
}

// run runs the save with every step and every write in the returned list.
func (f *promotionCrashFixture) run(t *testing.T, reg Registry, failing string, around func(string, bool) error) ([]string, error) {
	t.Helper()
	var steps []string
	engine := NewPromotionEngine(&promotionWrites{Registry: reg, around: func(write string, done bool) error {
		if !done {
			steps = append(steps, "record "+write)
		}
		return around(write, done)
	}}, nil)
	engine.files = orderedFiles{f: f, steps: &steps, failing: failing}
	_, err := engine.Run(t.Context(), f.projectID)
	return steps, err
}

func passes(string, bool) error { return nil }

// What a phase stands for is on the disk before the phase is recorded, so that a
// power loss after the draft is gone finds the copy.
func TestCopyIsOnTheDiskBeforeItsPhaseIsRecorded(t *testing.T) {
	copied := []string{"flush all of copy", "flush names in parent", "record staged"}
	installed := []string{"flush names in parent", "record installed", "record committed", "move draft", "record " + writeIntentDeleted}
	want := slices.Concat(copied, []string{"move chosen folder", "move copy"}, installed)

	f, reg := newPromotionCrashFixture(t)
	steps, err := f.run(t, reg, "", passes)
	testutil.FailErr(t, "run the save", err)
	if !slices.Equal(steps, want) {
		t.Fatalf("steps = %q want %q", steps, want)
	}

	t.Run("after an end between the moves and their record", func(t *testing.T) {
		f, reg := newPromotionCrashFixture(t)
		_, err := f.run(t, reg, "", at(string(PromotionInstalled), false, crash))
		if !errors.Is(err, errPromotionCrash) {
			t.Fatalf("run error = %v want crash", err)
		}
		steps, err := f.run(t, f.reopen(t), "", passes)
		testutil.FailErr(t, "go on", err)
		if !slices.Equal(steps, installed) {
			t.Fatalf("steps = %q want %q", steps, installed)
		}
	})
}

func TestCopyIncludesTheRepositoryWhenItIsFlushed(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	reg := newProjectRegistry(t)
	p, err := reg.Create(t.Context(), CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	f := &promotionCrashFixture{projectID: p.ID, source: p.Roots[0].Path, destination: t.TempDir()}
	_, err = NewPromotionEngine(reg, nil).Create(t.Context(), p.ID, f.destination, true)
	testutil.FailErr(t, "queue the save", err)
	var steps []string
	engine := NewPromotionEngine(reg, func(_ context.Context, path string) error {
		steps = append(steps, "create repository")
		return os.Mkdir(filepath.Join(path, ".git"), 0o700)
	})
	engine.files = orderedFiles{f: f, steps: &steps}
	_, err = engine.Run(t.Context(), p.ID)
	testutil.FailErr(t, "run the save", err)
	if len(steps) < 2 || steps[0] != "create repository" || steps[1] != "flush all of copy" {
		t.Fatalf("steps = %q, want the repository before the flush", steps)
	}
}

func TestDraftStaysWhenItsCopyCannotBeFlushed(t *testing.T) {
	for _, failing := range []string{"flush all of copy", "flush names in parent"} {
		t.Run(failing, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			_, err := f.run(t, reg, failing, passes)
			var stopped *PromotionStepError
			if !errors.As(err, &stopped) || !errors.Is(err, errFlush) {
				t.Fatalf("run error = %v, want the step to stop", err)
			}
			if _, err := os.Stat(filepath.Join(f.source, "idea.txt")); err != nil {
				t.Fatalf("draft after the failed flush: %v", err)
			}
			f.restart(t)
		})
	}
	t.Run("after the moves", func(t *testing.T) {
		f, reg := newPromotionCrashFixture(t)
		_, err := f.run(t, reg, "", at(string(PromotionInstalled), false, crash))
		if !errors.Is(err, errPromotionCrash) {
			t.Fatalf("run error = %v want crash", err)
		}
		reg = f.reopen(t)
		if _, err := f.run(t, reg, "flush names in parent", passes); !errors.Is(err, errFlush) {
			t.Fatalf("run error = %v, want the step to stop", err)
		}
		if got, err := reg.GetPromotion(t.Context(), f.projectID); err != nil || got.Phase != PromotionStaged {
			t.Fatalf("promotion after the failed flush = %#v err=%v", got, err)
		}
		f.restart(t)
	})
}

func (f *promotionCrashFixture) cancelWithSteps(t *testing.T, reg Registry, failing string, around func(string, bool) error) ([]string, error) {
	t.Helper()
	var steps []string
	engine := NewPromotionEngine(&promotionWrites{Registry: reg, around: func(write string, done bool) error {
		if !done {
			steps = append(steps, "record "+write)
		}
		return around(write, done)
	}}, nil)
	engine.files = orderedFiles{f: f, steps: &steps, failing: failing}
	_, err := engine.Cancel(t.Context(), f.projectID)
	return steps, err
}

func TestCancelFlushesParentFolderBeforeDeletingRow(t *testing.T) {
	t.Run("installed rollback uses files and flushes before cancel row delete", func(t *testing.T) {
		f, reg := newPromotionCrashFixture(t)
		stopPromotionAt(t, f, reg, string(PromotionInstalled), true)
		steps, err := f.cancelWithSteps(t, f.reopen(t), "", passes)
		testutil.FailErr(t, "cancel installed promotion", err)
		want := []string{
			"record " + writeCancelRequested,
			"move chosen folder",
			"move chosen folder",
			"flush names in parent",
			"record " + writeCancelCompleted,
		}
		if !slices.Equal(steps, want) {
			t.Fatalf("steps = %q want %q", steps, want)
		}
	})

	t.Run("repeated cancel with folders already in place still flushes before deleting row", func(t *testing.T) {
		f, reg := newPromotionCrashFixture(t)
		stopPromotionAt(t, f, reg, string(PromotionInstalled), true)
		// Interrupt after rollback removed stage and flushed, right before CancelPromotion deletes the row.
		_, err := f.cancelWithSteps(t, f.reopen(t), "", at(writeCancelCompleted, false, crash))
		if !errors.Is(err, errPromotionCrash) {
			t.Fatalf("first cancel error = %v want crash", err)
		}
		steps, err := f.cancelWithSteps(t, f.reopen(t), "", passes)
		testutil.FailErr(t, "repeated cancel", err)
		want := []string{
			"flush names in parent",
			"record " + writeCancelCompleted,
		}
		if !slices.Equal(steps, want) {
			t.Fatalf("steps = %q want %q", steps, want)
		}
	})

	t.Run("queued cancel with interrupted reservation uses files and flushes before deleting row", func(t *testing.T) {
		f, reg := newPromotionCrashFixture(t)
		_, reservation := promotionPaths(f.projectID, f.destination)
		testutil.FailErr(t, "reserve chosen folder", os.Rename(f.destination, reservation))
		steps, err := f.cancelWithSteps(t, reg, "", passes)
		testutil.FailErr(t, "cancel queued with reservation", err)
		want := []string{
			"record " + writeCancelRequested,
			"move chosen folder",
			"flush names in parent",
			"flush names in parent",
			"record " + writeCancelCompleted,
		}
		if !slices.Equal(steps, want) {
			t.Fatalf("steps = %q want %q", steps, want)
		}
	})
}

func TestCancelKeepsCancelRequestWhenFlushFails(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) *SQLRegistry
	}{
		{
			name: "queued",
			setup: func(_ *testing.T, _ *promotionCrashFixture, reg *SQLRegistry) *SQLRegistry {
				return reg
			},
		},
		{
			name: "staged",
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) *SQLRegistry {
				stopPromotionAt(t, f, reg, string(PromotionStaged), true)
				return f.reopen(t)
			},
		},
		{
			name: "installed",
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) *SQLRegistry {
				stopPromotionAt(t, f, reg, string(PromotionInstalled), true)
				return f.reopen(t)
			},
		},
		{
			name: "repeated cancel with folders already in place",
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) *SQLRegistry {
				stopPromotionAt(t, f, reg, string(PromotionInstalled), true)
				_, err := f.cancelWithSteps(t, f.reopen(t), "", at(writeCancelCompleted, false, crash))
				if !errors.Is(err, errPromotionCrash) {
					t.Fatalf("first cancel error = %v want crash", err)
				}
				return f.reopen(t)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			reg = tc.setup(t, f, reg)
			_, err := f.cancelWithSteps(t, reg, "flush names in parent", passes)
			var stopped *PromotionStepError
			if !errors.As(err, &stopped) || !errors.Is(err, errFlush) {
				t.Fatalf("cancel error = %v want PromotionStepError wrapping errFlush", err)
			}
			stored, getErr := f.reopen(t).GetPromotion(t.Context(), f.projectID)
			testutil.FailErr(t, "read promotion after failed cancel flush", getErr)
			if !stored.CancelRequested || stored.RecoveryCode != PromotionRecoveryStepFailed {
				t.Fatalf("stored promotion = %#v want cancel_requested=true recovery_code=step_failed", stored)
			}
			// Retrying via Run continues the cancel, flushes, and deletes the row.
			p, runErr := NewPromotionEngine(f.reopen(t), nil).Run(t.Context(), f.projectID)
			testutil.FailErr(t, "resume cancel after failed flush", runErr)
			if !p.IsDraft || p.Promotion != nil {
				t.Fatalf("project after resumed cancel = %#v", p)
			}
		})
	}
}

func TestRestoreDestinationAfterInterruptedStageUsesFilesAndFlushes(t *testing.T) {
	f, reg := newPromotionCrashFixture(t)
	_, reservation := promotionPaths(f.projectID, f.destination)
	testutil.FailErr(t, "reserve chosen folder", os.Rename(f.destination, reservation))

	_, err := f.run(t, reg, "flush names in parent", passes)
	var stopped *PromotionStepError
	if !errors.As(err, &stopped) || !errors.Is(err, errFlush) {
		t.Fatalf("run error = %v want PromotionStepError wrapping errFlush", err)
	}
	if _, statErr := os.Lstat(f.destination); statErr != nil {
		t.Fatalf("destination should be restored even when flush fails: %v", statErr)
	}
	stored, getErr := f.reopen(t).GetPromotion(t.Context(), f.projectID)
	testutil.FailErr(t, "read queued promotion", getErr)
	if stored.Phase != PromotionQueued || stored.RecoveryCode != PromotionRecoveryStepFailed {
		t.Fatalf("stored promotion = %#v want queued/step_failed", stored)
	}
	f.restart(t)
}

func TestCancelAfterPreparedCopyRemovalWithDeletedOrReplacedChosenFolder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace bool
	}{
		{name: "chosen_folder_deleted"},
		{name: "chosen_folder_replaced", replace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			stopPromotionAt(t, f, reg, string(PromotionStaged), true)
			testutil.FailErr(t, "remove chosen folder", os.Remove(f.destination))
			if tc.replace {
				testutil.FailErr(t, "replace chosen folder", os.Mkdir(f.destination, 0o700))
				testutil.FailErr(t, "write user file", os.WriteFile(filepath.Join(f.destination, "theirs.txt"), []byte("keep"), 0o600))
			}

			// Stop after removePreparedCopy and parent flush, right before CancelPromotion deletes the row.
			_, err := f.cancelWithSteps(t, f.reopen(t), "", at(writeCancelCompleted, false, crash))
			if !errors.Is(err, errPromotionCrash) {
				t.Fatalf("interrupted cancel error = %v want crash", err)
			}

			// Retrying cancel after restart must finish without demanding the deleted/replaced folder back.
			p, err := NewPromotionEngine(f.reopen(t), nil).Cancel(t.Context(), f.projectID)
			testutil.FailErr(t, "retry cancel after restart", err)
			if !p.IsDraft || p.Promotion != nil {
				t.Fatalf("project after resumed cancel = %#v, want draft with no promotion", p)
			}
			if _, err := os.Stat(filepath.Join(f.source, "idea.txt")); err != nil {
				t.Fatalf("draft missing after resumed cancel: %v", err)
			}
			stagePath, _ := promotionPaths(f.projectID, f.destination)
			if _, err := os.Lstat(stagePath); !os.IsNotExist(err) {
				t.Fatalf("stage folder still exists: %v", err)
			}
			if tc.replace {
				raw, readErr := os.ReadFile(filepath.Join(f.destination, "theirs.txt"))
				testutil.FailErr(t, "read replacement file", readErr)
				if string(raw) != "keep" {
					t.Fatalf("replacement file = %q, want keep", raw)
				}
			}
			if _, statErr := os.Lstat(stageFilePath(&Promotion{ProjectID: f.projectID, SourcePath: f.source}, stageStateFilename)); !os.IsNotExist(statErr) {
				t.Fatalf("stage state record not cleared after cancel: %v", statErr)
			}
		})
	}

	t.Run("without_removal_record_still_demands_chosen_folder", func(t *testing.T) {
		f, reg := newPromotionCrashFixture(t)
		stopPromotionAt(t, f, reg, string(PromotionStaged), true)
		testutil.FailErr(t, "remove chosen folder", os.Remove(f.destination))
		_, err := f.cancelWithSteps(t, f.reopen(t), "", at(writeCancelCompleted, false, crash))
		if !errors.Is(err, errPromotionCrash) {
			t.Fatalf("interrupted cancel error = %v want crash", err)
		}
		clearStageRecord(&Promotion{ProjectID: f.projectID, SourcePath: f.source})
		if _, err := NewPromotionEngine(f.reopen(t), nil).Cancel(t.Context(), f.projectID); err == nil {
			t.Fatal("cancel succeeded without removal record or chosen folder")
		}
	})
}
