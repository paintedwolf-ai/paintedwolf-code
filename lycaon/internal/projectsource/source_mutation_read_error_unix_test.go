//go:build unix

package projectsource

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCrossVolumeMoveRecoveryLeavesRowOpenOnUnreadableHold(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}
	service, p, root, _ := sourceMutationFixture(t)
	service.Effects.sameFilesystem = func(string, string) (bool, error) { return false, nil }
	heldParent := filepath.Join(root, "src")
	testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(heldParent, "tree"), 0o700))
	testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(heldParent, "tree", "a"), []byte("payload"), 0o600))

	interrupted := errors.New("simulated interruption before publication")
	ctx := WithSourceEffect(t.Context(), func() error { panic(interrupted) })
	id := uuid.NewString()
	func() {
		defer func() {
			if got, ok := recover().(error); !ok || !errors.Is(got, interrupted) {
				t.Fatalf("simulated crash: %v", got)
			}
		}()
		_, _ = service.Rename(ctx, id, p, SourceRenameRequest{RootID: p.Roots[0].ID, From: "src/tree", To: "moved"})
	}()

	row, _, err := service.Journal.load(t.Context(), id)
	testutil.FailErr(t, "load prepared move", err)
	plan := &row.Plan
	plan.DestinationIdentity, err = fspath.EntryIdentity(filepath.Join(plan.StageAbs, "entry"))
	testutil.FailErr(t, "identify staged destination", err)
	plan.HoldAbs = filepath.Join(heldParent, ".paintedwolf-move-"+id)
	plan.EffectStarted, plan.HoldStarted = true, true
	testutil.FailErr(t, "retain original before crash", os.Rename(plan.FromAbs, plan.HoldAbs))
	row.Status = SourceMutationPrepared
	testutil.FailErr(t, "persist crash boundary", service.Journal.update(t.Context(), row))

	testutil.FailErr(t, "block hold parent", os.Chmod(heldParent, 0o000))
	t.Cleanup(func() { _ = os.Chmod(heldParent, 0o700) })

	restarted := restartSourceMutations(t, service)
	recoverErr := restarted.Recover(t.Context())
	if !errors.Is(recoverErr, fs.ErrPermission) {
		t.Fatalf("Recover err = %v, want permission error", recoverErr)
	}
	stillOpen, found, err := restarted.Journal.load(t.Context(), id)
	testutil.FailErr(t, "load row after permission error", err)
	if !found || stillOpen.Status != SourceMutationPrepared {
		t.Fatalf("journal row after unreadable hold: found=%v status=%s err=%q, want prepared", found, stillOpen.Status, stillOpen.Error)
	}

	testutil.FailErr(t, "restore hold parent", os.Chmod(heldParent, 0o700))
	testutil.FailErr(t, "recover after permissions restored", restarted.Recover(t.Context()))
	committed, _, err := restarted.Journal.load(t.Context(), id)
	testutil.FailErr(t, "load committed row", err)
	if committed.Status != SourceMutationCommitted {
		t.Fatalf("recovery status = %s err = %q, want committed", committed.Status, committed.Error)
	}
	assertSourceHistoryFile(t, root, "moved/a", "payload")
}

func TestSourceMutationsPropagateUnreadableTargetErrors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}
	service, p, root, _ := sourceMutationFixture(t)
	blocked := filepath.Join(root, "blocked")
	testutil.FailErr(t, "mkdir blocked", os.MkdirAll(blocked, 0o700))
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(root, "item.txt"), []byte("hello"), 0o600))
	fromID, err := fspath.EntryIdentity(filepath.Join(root, "item.txt"))
	testutil.FailErr(t, "identify source", err)

	testutil.FailErr(t, "chmod blocked", os.Chmod(blocked, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o700) })

	t.Run("applySourceRename", func(t *testing.T) {
		plan := &sourceMutationPlan{
			Kind: "rename", RootID: p.Roots[0].ID, RootPath: root,
			FromPath: "item.txt", ToPath: "blocked/item.txt",
			FromAbs: filepath.Join(root, "item.txt"), ToAbs: filepath.Join(blocked, "item.txt"),
			Changed:                   true,
			sourceMutationPublication: sourceMutationPublication{EntryIdentity: fromID},
		}
		if err := applySourceRename(plan); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("applySourceRename err = %v, want permission error", err)
		}
	})

	t.Run("applySourceCopy", func(t *testing.T) {
		row := &sourceMutationRow{
			ID: uuid.NewString(),
			Plan: sourceMutationPlan{
				Kind: "copy", RootID: p.Roots[0].ID, RootPath: root,
				FromPath: "item.txt", ToPath: "blocked/copy.txt",
				FromAbs: filepath.Join(root, "item.txt"), ToAbs: filepath.Join(blocked, "copy.txt"),
				Changed:                   true,
				sourceMutationPublication: sourceMutationPublication{EntryIdentity: fromID},
			},
		}
		if err := service.Effects.applySourceCopy(t.Context(), row); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("applySourceCopy err = %v, want permission error", err)
		}
	})

	t.Run("applySourceRestore", func(t *testing.T) {
		row := &sourceMutationRow{
			ID: uuid.NewString(),
			Plan: sourceMutationPlan{
				Kind: "restore", RootID: p.Roots[0].ID, RootPath: root,
				Path: "blocked/restored.txt", AbsPath: filepath.Join(blocked, "restored.txt"),
				Changed: true,
			},
		}
		if err := service.Effects.applySourceRestore(t.Context(), row); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("applySourceRestore err = %v, want permission error", err)
		}
	})

	t.Run("verifySourceMutationApplied_rename", func(t *testing.T) {
		plan := &sourceMutationPlan{
			Kind: "rename", RootID: p.Roots[0].ID, RootPath: root,
			FromPath: "item.txt", ToPath: "blocked/item.txt",
			FromAbs: filepath.Join(root, "item.txt"), ToAbs: filepath.Join(blocked, "item.txt"),
			Changed:                   true,
			sourceMutationPublication: sourceMutationPublication{EntryIdentity: fromID},
		}
		if err := verifySourceMutationApplied(t.Context(), plan, nil); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("verifySourceMutationApplied(rename) err = %v, want permission error", err)
		}
	})

	t.Run("verifySourceMutationApplied_copy", func(t *testing.T) {
		plan := &sourceMutationPlan{
			Kind: "copy", RootID: p.Roots[0].ID, RootPath: root,
			ToPath: "blocked/copy.txt", ToAbs: filepath.Join(blocked, "copy.txt"),
			Changed: true,
		}
		if err := verifySourceMutationApplied(t.Context(), plan, nil); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("verifySourceMutationApplied(copy) err = %v, want permission error", err)
		}
	})
}

func TestSourceMutationRecoveryParentReplacedByFile(t *testing.T) {
	replaceDirWithFile := func(t *testing.T, dir string) {
		t.Helper()
		testutil.FailErr(t, "remove dir", os.RemoveAll(dir))
		testutil.FailErr(t, "replace dir with file", os.WriteFile(dir, []byte("now a file"), 0o600))
	}

	t.Run("rename", func(t *testing.T) {
		service, p, root, _ := sourceMutationFixture(t)
		parent := filepath.Join(root, "dir")
		testutil.FailErr(t, "mkdir parent", os.MkdirAll(parent, 0o700))
		testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(parent, "from.txt"), []byte("payload"), 0o600))

		interrupted := errors.New("simulated crash before rename")
		ctx := WithSourceEffect(t.Context(), func() error { panic(interrupted) })
		id := uuid.NewString()
		func() {
			defer func() {
				if got, ok := recover().(error); !ok || !errors.Is(got, interrupted) {
					t.Fatalf("simulated crash: %v", got)
				}
			}()
			_, _ = service.Rename(ctx, id, p, SourceRenameRequest{RootID: p.Roots[0].ID, From: "dir/from.txt", To: "dir/to.txt"})
		}()

		row, _, err := service.Journal.load(t.Context(), id)
		testutil.FailErr(t, "load prepared rename", err)
		row.Plan.EffectStarted = true
		testutil.FailErr(t, "mark rename effect started", service.Journal.update(t.Context(), row))

		replaceDirWithFile(t, parent)
		restarted := restartSourceMutations(t, service)
		testutil.FailErr(t, "recover rename with parent replaced by file", restarted.Recover(t.Context()))
		row, found, err := restarted.Journal.load(t.Context(), id)
		testutil.FailErr(t, "load rename row", err)
		if !found || row.Status != SourceMutationFailed {
			t.Fatalf("rename row after parent replaced by file: found=%v status=%s err=%q, want failed", found, row.Status, row.Error)
		}
	})

	t.Run("copy", func(t *testing.T) {
		service, p, root, _ := sourceMutationFixture(t)
		dstParent := filepath.Join(root, "dst")
		testutil.FailErr(t, "mkdir dst", os.MkdirAll(dstParent, 0o700))
		testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(root, "src.txt"), []byte("payload"), 0o600))

		interrupted := errors.New("simulated crash before copy publish")
		ctx := WithSourceEffect(t.Context(), func() error { panic(interrupted) })
		id := uuid.NewString()
		func() {
			defer func() {
				if got, ok := recover().(error); !ok || !errors.Is(got, interrupted) {
					t.Fatalf("simulated crash: %v", got)
				}
			}()
			_, _ = service.Copy(ctx, id, p, SourceCopyRequest{RootID: p.Roots[0].ID, From: "src.txt", To: "dst/copied.txt"})
		}()

		row, _, err := service.Journal.load(t.Context(), id)
		testutil.FailErr(t, "load prepared copy", err)
		row.Plan.EffectStarted = true
		testutil.FailErr(t, "mark copy effect started", service.Journal.update(t.Context(), row))

		replaceDirWithFile(t, dstParent)
		restarted := restartSourceMutations(t, service)
		testutil.FailErr(t, "recover copy with parent replaced by file", restarted.Recover(t.Context()))
		row, found, err := restarted.Journal.load(t.Context(), id)
		testutil.FailErr(t, "load copy row", err)
		if !found || row.Status != SourceMutationFailed {
			t.Fatalf("copy row after parent replaced by file: found=%v status=%s err=%q, want failed", found, row.Status, row.Error)
		}
	})

	t.Run("restore", func(t *testing.T) {
		service, p, root, _ := sourceMutationFixture(t)
		parent := filepath.Join(root, "dir")
		testutil.FailErr(t, "mkdir parent", os.MkdirAll(parent, 0o700))
		testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(parent, "item.txt"), []byte("payload"), 0o600))
		testutil.FailErr(t, "delete file", service.Delete(t.Context(), uuid.NewString(), p, SourceDeleteRequest{RootID: p.Roots[0].ID, Path: "dir/item.txt"}))

		history, err := service.History.State(t.Context(), p.ID)
		testutil.FailErr(t, "load history", err)
		if history.Undo == nil {
			t.Fatal("expected undoable delete entry")
		}
		interrupted := errors.New("simulated crash before restore publish")
		ctx := WithSourceEffect(t.Context(), func() error { panic(interrupted) })
		id := uuid.NewString()
		func() {
			defer func() {
				if got, ok := recover().(error); !ok || !errors.Is(got, interrupted) {
					t.Fatalf("simulated crash: %v", got)
				}
			}()
			_, _ = service.Undo(ctx, id, p, SourceHistoryMutationRequest{ExpectedEntryID: history.Undo.ID})
		}()

		row, _, err := service.Journal.load(t.Context(), id)
		testutil.FailErr(t, "load prepared restore", err)
		row.Plan.EffectStarted = true
		testutil.FailErr(t, "mark restore effect started", service.Journal.update(t.Context(), row))

		replaceDirWithFile(t, parent)
		restarted := restartSourceMutations(t, service)
		testutil.FailErr(t, "recover restore with parent replaced by file", restarted.Recover(t.Context()))
		row, found, err := restarted.Journal.load(t.Context(), id)
		testutil.FailErr(t, "load restore row", err)
		if !found || row.Status != SourceMutationFailed {
			t.Fatalf("restore row after parent replaced by file: found=%v status=%s err=%q, want failed", found, row.Status, row.Error)
		}
	})

	t.Run("move_held_entry", func(t *testing.T) {
		service, p, root, _ := sourceMutationFixture(t)
		service.Effects.sameFilesystem = func(string, string) (bool, error) { return false, nil }
		heldParent := filepath.Join(root, "src")
		testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(heldParent, "tree"), 0o700))
		testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(heldParent, "tree", "a"), []byte("payload"), 0o600))

		interrupted := errors.New("simulated crash before move publication")
		ctx := WithSourceEffect(t.Context(), func() error { panic(interrupted) })
		id := uuid.NewString()
		func() {
			defer func() {
				if got, ok := recover().(error); !ok || !errors.Is(got, interrupted) {
					t.Fatalf("simulated crash: %v", got)
				}
			}()
			_, _ = service.Rename(ctx, id, p, SourceRenameRequest{RootID: p.Roots[0].ID, From: "src/tree", To: "moved"})
		}()

		row, _, err := service.Journal.load(t.Context(), id)
		testutil.FailErr(t, "load prepared move", err)
		plan := &row.Plan
		plan.DestinationIdentity, err = fspath.EntryIdentity(filepath.Join(plan.StageAbs, "entry"))
		testutil.FailErr(t, "identify staged destination", err)
		plan.HoldAbs = filepath.Join(heldParent, ".paintedwolf-move-"+id)
		plan.EffectStarted, plan.HoldStarted = true, true
		testutil.FailErr(t, "retain original before crash", os.Rename(plan.FromAbs, plan.HoldAbs))
		row.Status = SourceMutationPrepared
		testutil.FailErr(t, "persist crash boundary", service.Journal.update(t.Context(), row))

		replaceDirWithFile(t, heldParent)
		restarted := restartSourceMutations(t, service)
		testutil.FailErr(t, "recover move with held parent replaced by file", restarted.Recover(t.Context()))
		settled, found, err := restarted.Journal.load(t.Context(), id)
		testutil.FailErr(t, "load move row", err)
		if !found || settled.Status != SourceMutationFailed {
			t.Fatalf("move row after held parent replaced by file: found=%v status=%s err=%q, want failed", found, settled.Status, settled.Error)
		}
	})
}
