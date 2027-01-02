package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

func TestRemovalRequiresAnotherReadableCopy(t *testing.T) {
	for _, step := range []struct {
		name    string
		write   string
		written bool
		restage bool
	}{
		{"restage", string(PromotionStaged), false, true},
		{"queued", string(PromotionStaged), false, false},
		{"staged", string(PromotionStaged), true, false},
		{"installed", string(PromotionInstalled), true, false},
	} {
		for _, state := range []string{"missing", "empty", "unreadable", "alias"} {
			t.Run(step.name+"/"+state, func(t *testing.T) {
				f, reg := newPromotionCrashFixture(t)
				stopPromotionAt(t, f, reg, step.write, step.written)
				stage, _ := promotionPaths(f.projectID, f.destination)
				backup := f.source + ".backup"
				testutil.FailErr(t, "move original", os.Rename(f.source, backup))
				switch state {
				case "alias":
					testutil.FailErr(t, "link to only copy", os.Symlink(stage, f.source))
				case "empty":
					testutil.FailErr(t, "empty draft", os.Mkdir(f.source, 0o700))
				case "unreadable":
					testutil.FailErr(t, "create link loop", os.Symlink(f.source, f.source))
				}
				engine := NewPromotionEngine(f.reopen(t), nil)
				var err error
				if step.restage {
					_, err = engine.Run(t.Context(), f.projectID)
				} else {
					_, err = engine.Cancel(t.Context(), f.projectID)
				}
				if err == nil {
					t.Fatal("removed the only readable copy")
				}
				if _, err := f.recover(t); err == nil {
					t.Fatal("recovery forgot the outstanding removal")
				}
				got, err := workspace.TreeSHA256(t.Context(), stage)
				testutil.FailErr(t, "read retained folder", err)
				if got != f.digest {
					t.Fatalf("retained digest %q, want %q", got, f.digest)
				}
				if state != "missing" {
					testutil.FailErr(t, "remove substitute", os.Remove(f.source))
				}
				testutil.FailErr(t, "restore original", os.Rename(backup, f.source))
				p, err := f.recover(t)
				testutil.FailErr(t, "resume after restoration", err)
				if step.restage {
					f.requireInstalled(t, p)
				} else {
					assertCanceledDraft(t, f, f.reopen(t))
				}
			})
		}
	}
}

func TestRemovalPreservesLateChanges(t *testing.T) {
	for _, action := range []string{"cancel", "restage", "resume"} {
		for _, change := range []string{"added", "edited", "replaced"} {
			t.Run(action+"/"+change, func(t *testing.T) {
				f, reg := newPromotionCrashFixture(t)
				stopPromotionAt(t, f, reg, string(PromotionStaged), action != "restage")
				stage, _ := promotionPaths(f.projectID, f.destination)
				if action == "resume" {
					engine := NewPromotionEngine(f.reopen(t), nil)
					engine.stageHooks = &stageTestHooks{removeTree: func(path string) error {
						testutil.FailErr(t, "interrupt after first removal", os.Remove(filepath.Join(path, "notes/a.md")))
						return errPromotionCrash
					}}
					if _, err := engine.Cancel(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
						t.Fatalf("interrupted cancellation returned %v", err)
					}
				}
				late := filepath.Join(stage, "notes", "new.txt")
				engine := NewPromotionEngine(f.reopen(t), nil)
				changed := false
				engine.stageHooks = &stageTestHooks{onRecordWrite: func(name string, _ int) {
					if changed || name != stageStateFilename {
						return
					}
					changed = true
					switch change {
					case "edited":
						late = filepath.Join(stage, "idea.txt")
					case "replaced":
						testutil.FailErr(t, "move prepared copy", os.Rename(stage, stage+".aside"))
						testutil.FailErr(t, "replace prepared folder", os.Mkdir(stage, 0o700))
						late = filepath.Join(stage, "idea.txt")
					}
					testutil.FailErr(t, "write late content", os.WriteFile(late, []byte("mine"), 0o600))
				}}
				var err error
				if action == "cancel" {
					_, err = engine.Cancel(t.Context(), f.projectID)
				} else {
					_, err = engine.Run(t.Context(), f.projectID)
				}
				if !changed || err == nil {
					t.Fatalf("late change injected = %t, removal error = %v", changed, err)
				}
				if _, err := f.recover(t); err == nil {
					t.Fatal("restart adopted a foreign change")
				}
				got, err := os.ReadFile(late)
				testutil.FailErr(t, "read foreign content", err)
				if string(got) != "mine" {
					t.Fatalf("foreign content changed to %q", got)
				}
			})
		}
	}
}

func TestRemovalObservesChangesDuringArchiveRead(t *testing.T) {
	for _, change := range []string{"added", "edited", "replaced", "saved folder gone", "saved folder deleted", "Finder only"} {
		t.Run(change, func(t *testing.T) {
			f, draft := newCommittedSave(t, true)
			reg := f.reopen(t)
			engine := NewPromotionEngine(reg, nil)
			lock := bloblifecycle.Folders(filepath.Dir(filepath.Dir(draft)))
			done := make(chan error, 1)
			late := filepath.Join(draft, "idea.txt")
			func() {
				lock.RLock()
				defer lock.RUnlock()
				go func() {
					_, err := engine.Run(t.Context(), f.projectID)
					done <- err
				}()
				// A pending writer excludes new readers even while this archive is open.
				for lock.TryRLock() {
					lock.RUnlock()
					select {
					case err := <-done:
						t.Fatalf("cleanup bypassed the archive reader: %v", err)
					case <-t.Context().Done():
						t.Fatal("cleanup never requested exclusive access")
					default:
						runtime.Gosched()
					}
				}
				switch change {
				case "Finder only":
					leaveOnlyFinderMetadata(t, f.destination)
					return
				case "saved folder deleted":
					testutil.FailErr(t, "delete saved folder", os.RemoveAll(f.destination))
					return
				case "saved folder gone":
					testutil.FailErr(t, "move saved folder", os.Rename(f.destination, f.destination+".aside"))
					return
				case "added":
					late = filepath.Join(draft, "notes", "late.md")
				case "replaced":
					testutil.FailErr(t, "move original tree", os.Rename(draft, draft+".aside"))
					testutil.FailErr(t, "replace tree", os.Mkdir(draft, 0o700))
				}
				testutil.FailErr(t, "write while reader holds archive", os.WriteFile(late, []byte("late"), 0o600))
			}()
			err := <-done
			if change == "saved folder gone" || change == "saved folder deleted" || change == "Finder only" {
				var step *PromotionStepError
				if !errors.As(err, &step) || step.Code != PromotionRecoveryCleanupFailed {
					t.Errorf("missing installed copy returned %v", err)
				}
				got, err := workspace.TreeSHA256(t.Context(), draft)
				testutil.FailErr(t, "read surviving draft", err)
				if got != f.digest {
					t.Fatalf("remaining draft digest %q, want %q", got, f.digest)
				}
				if change != "saved folder gone" {
					return
				}
				testutil.FailErr(t, "restore saved folder", os.Rename(f.destination+".aside", f.destination))
				f.restart(t)
				return
			}
			testutil.FailErr(t, "finish committed save", err)
			if got := f.leftover(t); !SamePath(got, draft) {
				t.Fatalf("leftover after restart = %q, want %q", got, draft)
			}
			got, err := os.ReadFile(late)
			testutil.FailErr(t, "read retained file", err)
			if string(got) != "late" {
				t.Fatalf("retained text = %q", got)
			}
		})
	}
}

func TestRemovalRecoversBetweenRenameAndUnlink(t *testing.T) {
	for _, change := range []string{"unchanged", "edited", "recreated"} {
		t.Run(change, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			name := strings.Repeat("x", 240)
			testutil.FailErr(t, "write long name", os.WriteFile(filepath.Join(f.source, name), []byte("draft"), 0o600))
			var err error
			f.digest, err = workspace.TreeSHA256(t.Context(), f.source)
			testutil.FailErr(t, "updated draft", err)
			stopPromotionAt(t, f, reg, string(PromotionStaged), true)
			reg = f.reopen(t)
			p, err := reg.GetPromotion(t.Context(), f.projectID)
			testutil.FailErr(t, "load promotion", err)
			engine := NewPromotionEngine(reg, nil)
			var held string
			original := filepath.Join(p.StagePath, "idea.txt")
			engine.stageHooks = &stageTestHooks{removeTree: func(path string) error {
				state, err := loadStageState(p)
				testutil.FailErr(t, "read removal state", err)
				entry := fseffect.TreeEntry{Rel: "idea.txt"}
				held = filepath.Join(path, entry.RemovalPath(state.TempName))
				testutil.FailErr(t, "stage conditional unlink", os.Rename(original, held))
				return errPromotionCrash
			}}
			if _, err := engine.Cancel(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
				t.Fatalf("interrupted cancellation returned %v", err)
			}
			switch change {
			case "edited":
				testutil.FailErr(t, "edit held entry", os.WriteFile(held, []byte("changed"), 0o600))
			case "recreated":
				testutil.FailErr(t, "recreate original", os.WriteFile(original, []byte("idea"), 0o600))
			}
			_, err = f.recover(t)
			if change == "unchanged" {
				testutil.FailErr(t, "finish interrupted removal", err)
				assertCanceledDraft(t, f, f.reopen(t))
				return
			}
			if err == nil {
				t.Fatal("recovery removed a changed tree")
			}
			_, err = os.Stat(held)
			testutil.FailErr(t, "preserve held entry", err)
		})
	}
}

func TestRemovalChecksTheDraftAfterRecordingThePlan(t *testing.T) {
	for _, change := range []string{"moved", "deleted", "replaced", "Finder only"} {
		t.Run(change, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			stopPromotionAt(t, f, reg, string(PromotionStaged), true)
			engine := NewPromotionEngine(f.reopen(t), nil)
			changed := false
			engine.stageHooks = &stageTestHooks{onRecordWrite: func(name string, _ int) {
				if changed || name != stageStateFilename {
					return
				}
				changed = true
				if change == "Finder only" {
					leaveOnlyFinderMetadata(t, f.source)
					return
				}
				if change == "deleted" {
					testutil.FailErr(t, "delete original", os.RemoveAll(f.source))
					return
				}
				testutil.FailErr(t, "move original", os.Rename(f.source, f.source+".aside"))
				if change == "replaced" {
					testutil.FailErr(t, "replace original", os.Mkdir(f.source, 0o700))
					testutil.FailErr(t, "unrelated content", os.WriteFile(filepath.Join(f.source, "other"), []byte("mine"), 0o600))
				}
			}}
			if _, err := engine.Cancel(t.Context(), f.projectID); !changed || err == nil {
				t.Fatalf("draft changed = %t, cancellation returned %v", changed, err)
			}
			if _, err := f.recover(t); err == nil {
				t.Fatal("restart deleted the only copy")
			}
			stage, _ := promotionPaths(f.projectID, f.destination)
			got, err := workspace.TreeSHA256(t.Context(), stage)
			testutil.FailErr(t, "read retained tree", err)
			if got != f.digest || !SamePath(f.leftover(t), stage) {
				t.Fatalf("expected the original content to remain at %s", stage)
			}
		})
	}
}

func leaveOnlyFinderMetadata(t *testing.T, path string) {
	t.Helper()
	names, err := os.ReadDir(path)
	testutil.FailErr(t, "list surviving folder", err)
	for _, entry := range names {
		testutil.FailErr(t, "empty folder in place", os.RemoveAll(filepath.Join(path, entry.Name())))
	}
	testutil.FailErr(t, "write Finder metadata", os.WriteFile(filepath.Join(path, ".DS_Store"), []byte("view"), 0o600))
}

type unsupportedDraftMove struct {
	diskPromotionFiles
	source string
}

func (u unsupportedDraftMove) RenameGuarded(from, to, identity string) error {
	if SamePath(from, u.source) {
		return fseffect.ErrUnsupported
	}
	return u.diskPromotionFiles.RenameGuarded(from, to, identity)
}

func TestSaveCompletesWhenCleanupCannotRenameExclusively(t *testing.T) {
	for _, step := range []string{"move draft", "remove entry"} {
		t.Run(step, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			engine := NewPromotionEngine(reg, nil)
			kept := f.source
			if step == "move draft" {
				engine.files = unsupportedDraftMove{source: f.source}
			} else {
				kept = promotedDraftRemovalPath(f.source)
				engine.stageHooks = &stageTestHooks{removeTree: func(string) error { return fseffect.ErrUnsupported }}
			}
			p, err := engine.Run(t.Context(), f.projectID)
			testutil.FailErr(t, "save with restricted cleanup", err)
			if p.IsDraft || p.Promotion != nil || !SamePath(p.LeftoverDraft, kept) || !SamePath(f.leftover(t), kept) {
				t.Fatalf("save did not finish with its retained draft at %q", kept)
			}
			for _, path := range []string{kept, f.destination} {
				got, err := workspace.TreeSHA256(t.Context(), path)
				testutil.FailErr(t, "read saved content", err)
				if got != f.digest {
					t.Fatalf("digest of %s = %q, want %q", path, got, f.digest)
				}
			}
		})
	}
}

func TestCancelStagedSaveWithoutRecordFiles(t *testing.T) {
	for _, change := range []string{"unchanged", "modified", "draft missing", "broken record", "interrupted", "interrupted then emptied"} {
		t.Run(change, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			stopPromotionAt(t, f, reg, string(PromotionStaged), true)
			store := f.reopen(t)
			p, err := store.GetPromotion(t.Context(), f.projectID)
			testutil.FailErr(t, "read staged save", err)
			clearStageRecord(p)
			switch change {
			case "modified":
				testutil.FailErr(t, "add file", os.WriteFile(filepath.Join(p.StagePath, "extra"), []byte("new"), 0o600))
			case "draft missing":
				testutil.FailErr(t, "move draft", os.Rename(f.source, f.source+".aside"))
			case "broken record":
				testutil.FailErr(t, "write broken record", os.Symlink("missing", stageFilePath(p, stageManifestFilename)))
			}
			if change == "interrupted" || change == "interrupted then emptied" {
				engine := NewPromotionEngine(store, nil)
				engine.stageHooks = &stageTestHooks{removeTree: func(path string) error {
					testutil.FailErr(t, "remove one file", os.Remove(filepath.Join(path, "idea.txt")))
					return errPromotionCrash
				}}
				if _, err := engine.Cancel(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
					t.Fatalf("interrupt cancellation: %v", err)
				}
				store = f.reopen(t)
				if change == "interrupted then emptied" {
					leaveOnlyFinderMetadata(t, f.source)
				}
			}
			before, err := workspace.TreeSHA256(t.Context(), p.StagePath)
			testutil.FailErr(t, "inspect stage", err)
			_, err = NewPromotionEngine(store, nil).Cancel(t.Context(), f.projectID)
			if change == "unchanged" || change == "interrupted" {
				testutil.FailErr(t, "cancel staged save", err)
				if _, err := os.Lstat(p.StagePath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("stage still present: %v", err)
				}
				got, err := workspace.TreeSHA256(t.Context(), f.source)
				if err != nil || got != f.digest {
					t.Fatalf("draft after cancellation = %q, %v", got, err)
				}
			} else {
				got, readErr := workspace.TreeSHA256(t.Context(), p.StagePath)
				if err == nil || readErr != nil || got != before {
					t.Fatalf("stage after cancellation = %q, %v, cancel error %v", got, readErr, err)
				}
			}
		})
	}
}

func TestRemovalPreservesLastCopyAfterDraftEmptied(t *testing.T) {
	for _, action := range []string{"cancel", "retry"} {
		t.Run(action, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			stopPromotionAt(t, f, reg, string(PromotionStaged), false)
			stage, _ := promotionPaths(f.projectID, f.destination)
			leaveOnlyFinderMetadata(t, f.source)
			for range 2 {
				next := NewPromotionEngine(f.reopen(t), nil)
				var err error
				if action == "cancel" {
					_, err = next.Cancel(t.Context(), f.projectID)
				} else {
					_, err = next.Run(t.Context(), f.projectID)
				}
				got, readErr := workspace.TreeSHA256(t.Context(), stage)
				if err == nil || readErr != nil || got != f.digest {
					t.Fatalf("%s returned %v, last copy = %q, %v", action, err, got, readErr)
				}
			}
		})
	}
}

func TestEmptyDraftNeedsAnIntactPlanToDiscardGitFiles(t *testing.T) {
	for _, change := range []string{"missing", "missing entries", "missing identity", "wrong path", "incomplete JSON"} {
		t.Run(change, func(t *testing.T) {
			f, reg := newPromotionCrashFixtureWithGit(t, true)
			leaveOnlyFinderMetadata(t, f.source)
			testutil.FailErr(t, "empty draft", os.Remove(filepath.Join(f.source, fseffect.FinderFile)))
			init := func(_ context.Context, dir string) error {
				return os.MkdirAll(filepath.Join(dir, ".git", "objects"), 0o700)
			}
			engine := NewPromotionEngine(&promotionWrites{Registry: reg, around: at(string(PromotionStaged), true, crash)}, init)
			if _, err := engine.Run(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
				t.Fatalf("staging returned %v", err)
			}
			p, err := reg.GetPromotion(t.Context(), f.projectID)
			testutil.FailErr(t, "read staged promotion", err)
			plan, err := loadStageManifest(p)
			testutil.FailErr(t, "load draft plan", err)
			path := stageFilePath(p, stageManifestFilename)
			switch change {
			case "missing":
				testutil.FailErr(t, "lose plan", os.Remove(path))
			case "incomplete JSON":
				testutil.FailErr(t, "truncate plan", os.WriteFile(path, []byte("{"), 0o600))
			default:
				switch change {
				case "missing entries":
					plan.Entries = nil
				case "missing identity":
					plan.SourceID = ""
				case "wrong path":
					plan.StagePath = f.source
				}
				testutil.FailErr(t, "damage plan", writeStageJSON(p, stageManifestFilename, plan, nil))
			}
			if _, err := NewPromotionEngine(f.reopen(t), nil).Cancel(t.Context(), f.projectID); err == nil {
				t.Fatal("canceled with no proof of the original draft contents")
			}
			if got, err := workspace.TreeSHA256(t.Context(), p.StagePath); err != nil || got != p.ManifestSHA256 {
				t.Fatalf("prepared copy changed: %q, %v", got, err)
			}
		})
	}
}

func TestFinderNameDoesNotHideADirectory(t *testing.T) {
	f, reg := newPromotionCrashFixture(t)
	leaveOnlyFinderMetadata(t, f.source)
	path := filepath.Join(f.source, fseffect.FinderFile)
	testutil.FailErr(t, "remove Finder file", os.Remove(path))
	testutil.FailErr(t, "create same-named folder", os.Mkdir(path, 0o700))
	if empty, err := dirIsEmpty(f.source); err != nil || empty {
		t.Fatalf("draft with a directory is empty = %v, %v", empty, err)
	}
	stopPromotionAt(t, f, reg, string(PromotionStaged), true)
	testutil.FailErr(t, "remove original directory", os.Remove(path))
	if _, err := NewPromotionEngine(f.reopen(t), nil).Cancel(t.Context(), f.projectID); err == nil {
		t.Fatal("cancellation discarded the only copy of the directory")
	}
	stage, _ := promotionPaths(f.projectID, f.destination)
	if info, err := os.Lstat(filepath.Join(stage, fseffect.FinderFile)); err != nil || !info.IsDir() {
		t.Fatalf("directory did not survive: %v", err)
	}
}

func TestInterruptedRemovalCannotAdoptAReplacementPlan(t *testing.T) {
	for _, initial := range []string{"queued", "staged", "no state", "digest only", "plan lost"} {
		t.Run(initial, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			stopPromotionAt(t, f, reg, string(PromotionStaged), initial != "queued")
			p, err := reg.GetPromotion(t.Context(), f.projectID)
			testutil.FailErr(t, "read promotion", err)
			plan, err := loadStageManifest(p)
			testutil.FailErr(t, "read original plan", err)
			switch initial {
			case "no state":
				testutil.FailErr(t, "lose state", os.Remove(stageFilePath(p, stageStateFilename)))
			case "digest only":
				clearStageRecord(p)
			}
			run := func(engine *PromotionEngine) error {
				if initial == "queued" {
					_, err := engine.Run(t.Context(), f.projectID)
					return err
				}
				_, err := engine.Cancel(t.Context(), f.projectID)
				return err
			}
			engine := NewPromotionEngine(f.reopen(t), nil)
			engine.stageHooks = &stageTestHooks{removeTree: func(string) error { return errPromotionCrash }}
			if err := run(engine); !errors.Is(err, errPromotionCrash) {
				t.Fatalf("stop before first unlink: %v", err)
			}
			leaveOnlyFinderMetadata(t, f.source)
			testutil.FailErr(t, "empty draft", os.Remove(filepath.Join(f.source, fseffect.FinderFile)))
			if initial == "plan lost" {
				testutil.FailErr(t, "lose plan", os.Remove(stageFilePath(p, stageManifestFilename)))
			} else {
				plan.Entries = plan.Entries[:0]
				testutil.FailErr(t, "replace plan", writeStageJSON(p, stageManifestFilename, plan, nil))
			}
			for range 2 {
				err := run(NewPromotionEngine(f.reopen(t), nil))
				got, readErr := workspace.TreeSHA256(t.Context(), p.StagePath)
				if err == nil || readErr != nil || got != f.digest {
					t.Fatalf("removal returned %v, last copy = %q, %v", err, got, readErr)
				}
			}
		})
	}
}

func TestInterruptedRemovalUsesOnlyItsOwnProofOfAnEmptyDraft(t *testing.T) {
	for _, change := range []string{"plan lost", "proof lost"} {
		t.Run(change, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			leaveOnlyFinderMetadata(t, f.source)
			stopPromotionAt(t, f, reg, string(PromotionStaged), true)
			p, err := reg.GetPromotion(t.Context(), f.projectID)
			testutil.FailErr(t, "read promotion", err)
			engine := NewPromotionEngine(f.reopen(t), nil)
			engine.stageHooks = &stageTestHooks{removeTree: func(string) error { return errPromotionCrash }}
			if _, err := engine.Cancel(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
				t.Fatalf("stop before first unlink: %v", err)
			}
			if change == "plan lost" {
				testutil.FailErr(t, "lose plan", os.Remove(stageFilePath(p, stageManifestFilename)))
				_, err = NewPromotionEngine(f.reopen(t), nil).Cancel(t.Context(), f.projectID)
				testutil.FailErr(t, "finish removal", err)
				if _, err := os.Lstat(p.StagePath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("prepared copy remains: %v", err)
				}
				return
			}
			state, err := loadStageState(p)
			testutil.FailErr(t, "read removal record", err)
			if state.Removal == nil || !state.Removal.EmptyDraft {
				t.Fatal("removal did not record the empty draft")
			}
			state.Removal.EmptyDraft = false
			testutil.FailErr(t, "drop proof", writeStageJSON(p, stageStateFilename, state, nil))
			for range 2 {
				_, err = NewPromotionEngine(f.reopen(t), nil).Cancel(t.Context(), f.projectID)
				got, readErr := workspace.TreeSHA256(t.Context(), p.StagePath)
				if err == nil || readErr != nil || got != p.ManifestSHA256 {
					t.Fatalf("removal returned %v, prepared copy = %q, %v", err, got, readErr)
				}
			}
		})
	}
}
