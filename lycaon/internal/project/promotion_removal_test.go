package project

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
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
		for _, state := range []string{"missing", "empty", "unreadable"} {
			t.Run(step.name+"/"+state, func(t *testing.T) {
				f, reg := newPromotionCrashFixture(t)
				stopPromotionAt(t, f, reg, step.write, step.written)
				stage, _ := promotionPaths(f.projectID, f.destination)
				backup := f.source + ".backup"
				testutil.FailErr(t, "move original", os.Rename(f.source, backup))
				switch state {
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
	for _, change := range []string{"added", "edited", "replaced"} {
		t.Run(change, func(t *testing.T) {
			f, draft := newCommittedSave(t, true)
			reg := f.reopen(t)
			engine := NewPromotionEngine(reg, nil)
			lock := bloblifecycle.ForDevice(filepath.Dir(filepath.Dir(draft)))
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
				case "added":
					late = filepath.Join(draft, "notes", "late.md")
				case "replaced":
					testutil.FailErr(t, "move original tree", os.Rename(draft, draft+".aside"))
					testutil.FailErr(t, "replace tree", os.Mkdir(draft, 0o700))
				}
				testutil.FailErr(t, "write while reader holds archive", os.WriteFile(late, []byte("late"), 0o600))
			}()
			testutil.FailErr(t, "finish committed save", <-done)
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
