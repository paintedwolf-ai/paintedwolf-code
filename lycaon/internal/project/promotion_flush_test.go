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

func (o orderedFiles) Rename(from, to string) error {
	if err := o.step("move", from); err != nil {
		return err
	}
	return diskPromotionFiles{}.Rename(from, to)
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
	installed := []string{"flush names in parent", "record installed", "record committed", "record " + writeIntentDeleted}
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
