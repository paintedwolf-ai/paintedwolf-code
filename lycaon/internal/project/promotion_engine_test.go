package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

func TestPromotionEngineCompletesWithoutDeletingSourceEarly(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	reg := newProjectRegistry(t)
	p, err := reg.Create(ctx, CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	source := p.Roots[0].Path
	testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(source, "idea.txt"), []byte("complete"), 0o600))
	destination := t.TempDir()
	engine := NewPromotionEngine(reg, nil)
	_, err = engine.Create(ctx, p.ID, destination, false)
	testutil.FailErr(t, "create promotion", err)
	if _, err := os.Stat(source); err != nil {
		t.Fatalf("source disappeared before commit: %v", err)
	}
	p, err = engine.Run(ctx, p.ID)
	testutil.FailErr(t, "run promotion", err)
	if p.IsDraft || p.Promotion != nil || p.Roots[0].Kind != RootKindAttached {
		t.Fatalf("promoted project = %#v", p)
	}
	if _, err := os.Stat(filepath.Join(destination, "idea.txt")); err != nil {
		t.Fatalf("installed file missing: %v", err)
	}
	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Fatalf("source retained after commit: %v", err)
	}
}

func TestPromotionCommitNamesOnlyAnUnnamedDraft(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	for _, tc := range []struct {
		name     string
		draft    string
		wantName func(string) string
	}{
		{name: "unnamed", wantName: filepath.Base},
		{name: "explicit", draft: "Research notes", wantName: func(string) string { return "Research notes" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := newProjectRegistry(t)
			p, err := reg.Create(ctx, CreateParams{Draft: true, Name: tc.draft})
			testutil.FailErr(t, "create draft", err)
			destination := t.TempDir()
			engine := NewPromotionEngine(reg, nil)
			_, err = engine.Create(ctx, p.ID, destination, false)
			testutil.FailErr(t, "create promotion", err)
			p, err = engine.Run(ctx, p.ID)
			testutil.FailErr(t, "run promotion", err)
			if p.Name != tc.wantName(destination) {
				t.Fatalf("project name = %q want %q", p.Name, tc.wantName(destination))
			}
		})
	}
}

func TestPromotionEngineRecoversInterruptedInstall(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := context.Background()
	reg := newProjectRegistry(t)
	p, err := reg.Create(ctx, CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(p.Roots[0].Path, "idea.txt"), []byte("recover"), 0o600))
	destination := t.TempDir()
	engine := NewPromotionEngine(reg, nil)
	promotion, err := engine.Create(ctx, p.ID, destination, false)
	testutil.FailErr(t, "create promotion", err)
	plan, rootMode, _, err := workspace.PlanTreeExact(ctx, promotion.SourcePath)
	testutil.FailErr(t, "plan stage", err)
	testutil.FailErr(t, "copy stage", workspace.CopyTreeExact(ctx, promotion.SourcePath, promotion.StagePath, plan, rootMode, nil))
	digest, err := workspace.TreeSHA256(ctx, promotion.StagePath)
	testutil.FailErr(t, "hash stage", err)
	_, err = reg.AdvancePromotion(ctx, p.ID, PromotionQueued, PromotionStaged, digest, digest, PromotionRecoveryNone)
	testutil.FailErr(t, "mark staged", err)
	testutil.FailErr(t, "reserve destination", os.Rename(destination, promotion.ReservationPath))
	testutil.FailErr(t, "install stage", os.Rename(promotion.StagePath, destination))

	p, err = engine.Run(ctx, p.ID)
	testutil.FailErr(t, "recover promotion", err)
	if p.IsDraft || p.Promotion != nil {
		t.Fatalf("recovered project = %#v", p)
	}
	if got, err := os.ReadFile(filepath.Join(destination, "idea.txt")); err != nil || string(got) != "recover" {
		t.Fatalf("installed content = %q err=%v", got, err)
	}
}

func TestPromotionEngineRecoversAfterDestinationReservation(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	reg := newProjectRegistry(t)
	p, err := reg.Create(ctx, CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(p.Roots[0].Path, "idea.txt"), []byte("resume rename"), 0o600))
	destination := t.TempDir()
	engine := NewPromotionEngine(reg, nil)
	promotion, err := engine.Create(ctx, p.ID, destination, false)
	testutil.FailErr(t, "create promotion", err)
	testutil.FailErr(t, "stage", engine.stage(ctx, promotion))
	promotion, err = reg.GetPromotion(ctx, p.ID)
	testutil.FailErr(t, "get staged promotion", err)
	testutil.FailErr(t, "reserve destination", os.Rename(destination, promotion.ReservationPath))

	p, err = engine.Run(ctx, p.ID)
	testutil.FailErr(t, "resume promotion", err)
	if p.IsDraft || p.Promotion != nil {
		t.Fatalf("resumed project = %#v", p)
	}
	if got, readErr := os.ReadFile(filepath.Join(destination, "idea.txt")); readErr != nil || string(got) != "resume rename" {
		t.Fatalf("installed content = %q err=%v", got, readErr)
	}
}

func TestPromotionEngineLeavesIntentAndSourceOnStageFailure(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	reg := newProjectRegistry(t)
	p, err := reg.Create(ctx, CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	destination := t.TempDir()
	engine := NewPromotionEngine(reg, func(context.Context, string) error {
		return os.ErrPermission
	})
	_, err = engine.Create(ctx, p.ID, destination, true)
	testutil.FailErr(t, "create promotion", err)
	_, err = engine.Run(ctx, p.ID)
	if err == nil {
		t.Fatal("expected git initialization failure")
	}
	got, err := reg.Get(ctx, p.ID)
	testutil.FailErr(t, "get draft", err)
	if !got.IsDraft || got.Promotion == nil || got.Promotion.RecoveryCode != PromotionRecoveryStepFailed {
		t.Fatalf("failed promotion = %#v", got)
	}
	if _, err := os.Stat(got.Roots[0].Path); err != nil {
		t.Fatalf("source missing after failure: %v", err)
	}
}

func TestSQLPromotionRecoversCommittedCleanupAfterRestart(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "store.db")
	sqlDB, err := db.Open(dbPath)
	testutil.FailErr(t, "open store", err)
	reg := NewSQLRegistry(sqlDB)
	p, err := reg.Create(ctx, CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	source := p.Roots[0].Path
	testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(source, "idea.txt"), []byte("restart"), 0o600))
	destination := t.TempDir()
	engine := NewPromotionEngine(reg, nil)
	promotion, err := engine.Create(ctx, p.ID, destination, false)
	testutil.FailErr(t, "create promotion", err)
	testutil.FailErr(t, "stage", engine.stage(ctx, promotion))
	promotion, err = reg.GetPromotion(ctx, p.ID)
	testutil.FailErr(t, "get staged", err)
	testutil.FailErr(t, "install", engine.install(ctx, promotion))
	promotion, err = reg.GetPromotion(ctx, p.ID)
	testutil.FailErr(t, "get installed", err)
	committed, err := engine.commit(ctx, promotion)
	testutil.FailErr(t, "commit", err)
	if committed.Promotion == nil || committed.Promotion.Phase != PromotionCommitted {
		t.Fatalf("committed project = %#v", committed)
	}
	if committed.Name != filepath.Base(destination) {
		t.Fatalf("committed name = %q want %q", committed.Name, filepath.Base(destination))
	}
	if committed.Roots[0].Label != filepath.Base(destination) {
		t.Fatalf("committed root label = %q want %q", committed.Roots[0].Label, filepath.Base(destination))
	}
	if _, err := os.Stat(source); err != nil {
		t.Fatalf("source removed before committed cleanup: %v", err)
	}
	testutil.FailErr(t, "close store", sqlDB.Close())

	sqlDB, err = db.Open(dbPath)
	testutil.FailErr(t, "reopen store", err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	reg = NewSQLRegistry(sqlDB)
	engine = NewPromotionEngine(reg, nil)
	p, err = engine.Run(ctx, p.ID)
	testutil.FailErr(t, "recover cleanup", err)
	if p.Promotion != nil || p.IsDraft {
		t.Fatalf("recovered project = %#v", p)
	}
	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Fatalf("source remains after recovery cleanup: %v", err)
	}
}

func TestPromotionCancelRollsInstalledTreeBackToDraft(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	reg := newProjectRegistry(t)
	p, err := reg.Create(ctx, CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(p.Roots[0].Path, "idea.txt"), []byte("cancel"), 0o600))
	destination := t.TempDir()
	engine := NewPromotionEngine(reg, nil)
	promotion, err := engine.Create(ctx, p.ID, destination, false)
	testutil.FailErr(t, "create promotion", err)
	testutil.FailErr(t, "stage", engine.stage(ctx, promotion))
	promotion, err = reg.GetPromotion(ctx, p.ID)
	testutil.FailErr(t, "get staged", err)
	testutil.FailErr(t, "install", engine.install(ctx, promotion))
	p, err = engine.Cancel(ctx, p.ID)
	testutil.FailErr(t, "cancel", err)
	if !p.IsDraft || p.Promotion != nil || p.Roots[0].Kind != RootKindDraft {
		t.Fatalf("canceled project = %#v", p)
	}
	empty, err := dirIsEmpty(destination)
	testutil.FailErr(t, "read destination", err)
	if !empty {
		t.Fatal("destination is not empty after cancellation")
	}
	if got, err := os.ReadFile(filepath.Join(p.Roots[0].Path, "idea.txt")); err != nil || string(got) != "cancel" {
		t.Fatalf("draft content = %q err=%v", got, err)
	}
}

func TestPromotionCancelPreservesDraftChangedAfterInstall(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	reg := newProjectRegistry(t)
	p, err := reg.Create(ctx, CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	sourceFile := filepath.Join(p.Roots[0].Path, "idea.txt")
	testutil.FailErr(t, "write draft", os.WriteFile(sourceFile, []byte("staged"), 0o600))
	destination := t.TempDir()
	engine := NewPromotionEngine(reg, nil)
	promotion, err := engine.Create(ctx, p.ID, destination, false)
	testutil.FailErr(t, "create promotion", err)
	testutil.FailErr(t, "stage", engine.stage(ctx, promotion))
	promotion, err = reg.GetPromotion(ctx, p.ID)
	testutil.FailErr(t, "get staged", err)
	testutil.FailErr(t, "install", engine.install(ctx, promotion))
	testutil.FailErr(t, "change draft", os.WriteFile(sourceFile, []byte("newer draft"), 0o600))

	p, err = engine.Cancel(ctx, p.ID)
	testutil.FailErr(t, "cancel", err)
	got, err := os.ReadFile(sourceFile)
	testutil.FailErr(t, "read preserved draft", err)
	if string(got) != "newer draft" || !p.IsDraft || p.Promotion != nil {
		t.Fatalf("canceled project = %#v content = %q", p, got)
	}
}

// A cancel can be interrupted between any two folder steps. The next one goes on
// from there, and never deletes a file saved into the chosen folder.
func TestPromotionCancelGoesOnFromAnyFolderStep(t *testing.T) {
	uninstall := func(f *promotionCrashFixture) error {
		stage, _ := promotionPaths(f.projectID, f.destination)
		return os.Rename(f.destination, stage)
	}
	restore := func(f *promotionCrashFixture) error {
		_, reservation := promotionPaths(f.projectID, f.destination)
		return errors.Join(uninstall(f), os.Rename(reservation, f.destination))
	}
	for _, tc := range []struct {
		name        string
		interrupted func(*promotionCrashFixture) error
		changeable  bool
	}{
		{name: "nothing done yet", interrupted: func(*promotionCrashFixture) error { return nil }, changeable: true},
		{name: "workspace uninstalled", interrupted: uninstall, changeable: true},
		{name: "chosen folder restored", interrupted: restore},
		{name: "stage removed", interrupted: func(f *promotionCrashFixture) error {
			stage, _ := promotionPaths(f.projectID, f.destination)
			return errors.Join(restore(f), os.RemoveAll(stage))
		}},
	} {
		// The folders are the same on both sides of the write that ends the install.
		for _, recorded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/recorded=%t", tc.name, recorded), func(t *testing.T) {
				f, reg := newPromotionCrashFixture(t)
				_, err := NewPromotionEngine(&promotionWrites{Registry: reg, around: at(string(PromotionInstalled), recorded, crash)}, nil).Run(t.Context(), f.projectID)
				if !errors.Is(err, errPromotionCrash) {
					t.Fatalf("run error = %v want crash", err)
				}
				engine := NewPromotionEngine(f.reopen(t), nil)
				added := filepath.Join(f.destination, "added.txt")
				if tc.changeable {
					testutil.FailErr(t, "save into the chosen folder", os.WriteFile(added, []byte("added"), 0o600))
				}
				testutil.FailErr(t, "interrupt the cancel", tc.interrupted(f))
				if tc.changeable {
					stage, _ := promotionPaths(f.projectID, f.destination)
					if _, err := engine.Cancel(t.Context(), f.projectID); err == nil {
						t.Fatal("cancel accepted a changed folder")
					}
					// Files the host did not write stay in the prepared copy and do
					// not block putting the chosen folder back.
					preserved := filepath.Join(stage, "added.txt")
					if got, err := os.ReadFile(preserved); err != nil || string(got) != "added" {
						t.Fatalf("added file = %q err=%v", got, err)
					}
					if empty, err := dirIsEmpty(f.destination); err != nil || !empty {
						t.Fatalf("chosen folder not restored: empty=%t err=%v", empty, err)
					}
					testutil.FailErr(t, "take the added file away", os.Remove(preserved))
				}
				p, err := engine.Cancel(t.Context(), f.projectID)
				testutil.FailErr(t, "cancel", err)
				if !p.IsDraft || p.Promotion != nil {
					t.Fatalf("canceled project = %#v", p)
				}
				empty, err := dirIsEmpty(f.destination)
				testutil.FailErr(t, "read the chosen folder", err)
				stage, reservation := promotionPaths(f.projectID, f.destination)
				for _, path := range []string{stage, reservation} {
					if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("%s remains after the cancel: %v", path, err)
					}
				}
				if !empty {
					t.Fatal("the chosen folder is not empty after the cancel")
				}
			})
		}
	}
}

// A cancel that meets a changed copy puts the chosen folder back immediately,
// keeps and names the copy, and finishes once the copy is removed or restored.
func TestRefusedCancelRestoresChosenFolderAndNamesChangedCopy(t *testing.T) {
	for _, tc := range []struct {
		name        string
		interrupted func(stage, reservation, destination string) error
		extraFile   string
		removeCopy  bool
	}{
		{
			name: "chosen folder reserved, file removed",
			interrupted: func(_, reservation, destination string) error {
				return os.Rename(destination, reservation)
			},
			extraFile: "added.txt",
		},
		{
			name: "workspace installed, Finder metadata, copy removed",
			interrupted: func(stage, reservation, destination string) error {
				return errors.Join(os.Rename(destination, reservation), os.Rename(stage, destination))
			},
			extraFile:  ".DS_Store",
			removeCopy: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			chosenID, err := fspath.EntryIdentity(f.destination)
			testutil.FailErr(t, "identify chosen folder", err)
			_, err = NewPromotionEngine(&promotionWrites{Registry: reg, around: at(string(PromotionStaged), true, crash)}, nil).Run(t.Context(), f.projectID)
			if !errors.Is(err, errPromotionCrash) {
				t.Fatalf("run error = %v want crash", err)
			}
			stage, reservation := promotionPaths(f.projectID, f.destination)
			testutil.FailErr(t, "save into the copy", os.WriteFile(filepath.Join(stage, tc.extraFile), []byte("added"), 0o600))
			testutil.FailErr(t, "interrupt the install", tc.interrupted(stage, reservation, f.destination))
			reg = f.reopen(t)
			engine := NewPromotionEngine(reg, nil)
			if _, err := engine.Cancel(t.Context(), f.projectID); err == nil {
				t.Fatal("cancel accepted a changed copy")
			}
			restoredID, err := fspath.EntryIdentity(f.destination)
			testutil.FailErr(t, "identify restored chosen folder", err)
			if restoredID != chosenID {
				t.Fatalf("chosen folder identity = %q want %q", restoredID, chosenID)
			}
			if _, err := os.Lstat(reservation); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("reservation remains: %v", err)
			}
			if got, err := os.ReadFile(filepath.Join(stage, tc.extraFile)); err != nil || string(got) != "added" {
				t.Fatalf("preserved file = %q err=%v", got, err)
			}
			one, err := reg.Get(t.Context(), f.projectID)
			testutil.FailErr(t, "read project", err)
			all, err := reg.List(t.Context())
			testutil.FailErr(t, "list projects", err)
			for _, p := range []Project{*one, all[0]} {
				if p.LeftoverDraft != stage || !p.Promotion.CancelRequested || p.Promotion.RecoveryCode != PromotionRecoveryStepFailed {
					t.Errorf("project = %#v want leftover=%q cancel_requested=true recovery=%s", p.Promotion, stage, PromotionRecoveryStepFailed)
				}
			}
			if tc.removeCopy {
				testutil.FailErr(t, "remove prepared copy", os.RemoveAll(stage))
			} else {
				testutil.FailErr(t, "take the added file away", os.Remove(filepath.Join(stage, tc.extraFile)))
			}
			// A later Run continues the cancel and never finishes the save.
			p, err := engine.Run(t.Context(), f.projectID)
			testutil.FailErr(t, "run continues cancel", err)
			if empty, err := dirIsEmpty(f.destination); !p.IsDraft || p.Promotion != nil || p.LeftoverDraft != "" || err != nil || !empty {
				t.Fatalf("canceled project = %#v, chosen folder empty = %t, %v", p, empty, err)
			}
		})
	}
}

// From every state of the folders before commit, the person can end the save
// with what the app shows, and no save finishes after a cancel.
func TestPromotionCancelInvariantEveryFolderState(t *testing.T) {
	t.Run("missing copy with chosen folder reserved restores and ends", func(t *testing.T) {
		for _, phase := range []PromotionPhase{PromotionStaged, PromotionInstalled} {
			t.Run(string(phase), func(t *testing.T) {
				f, reg := newPromotionCrashFixture(t)
				chosenID, err := fspath.EntryIdentity(f.destination)
				testutil.FailErr(t, "identify chosen folder", err)
				_, err = NewPromotionEngine(&promotionWrites{Registry: reg, around: at(string(phase), true, crash)}, nil).Run(t.Context(), f.projectID)
				if !errors.Is(err, errPromotionCrash) {
					t.Fatalf("run error = %v want crash", err)
				}
				stage, reservation := promotionPaths(f.projectID, f.destination)
				if phase == PromotionStaged {
					testutil.FailErr(t, "reserve chosen folder", os.Rename(f.destination, reservation))
					testutil.FailErr(t, "delete copy", os.RemoveAll(stage))
				} else {
					testutil.FailErr(t, "delete installed copy", os.RemoveAll(f.destination))
				}
				engine := NewPromotionEngine(f.reopen(t), nil)
				p, err := engine.Cancel(t.Context(), f.projectID)
				testutil.FailErr(t, "cancel with missing copy", err)
				if !p.IsDraft || p.Promotion != nil || p.LeftoverDraft != "" {
					t.Fatalf("canceled project = %#v", p)
				}
				gotID, err := fspath.EntryIdentity(f.destination)
				testutil.FailErr(t, "identify restored folder", err)
				if gotID != chosenID {
					t.Fatalf("restored identity = %q want %q", gotID, chosenID)
				}
			})
		}
	})

	t.Run("all three folders present names copy and finishes once copy is removed", func(t *testing.T) {
		f, reg := newPromotionCrashFixture(t)
		chosenID, err := fspath.EntryIdentity(f.destination)
		testutil.FailErr(t, "identify chosen folder", err)
		_, err = NewPromotionEngine(&promotionWrites{Registry: reg, around: at(string(PromotionInstalled), true, crash)}, nil).Run(t.Context(), f.projectID)
		if !errors.Is(err, errPromotionCrash) {
			t.Fatalf("run error = %v want crash", err)
		}
		stage, _ := promotionPaths(f.projectID, f.destination)
		testutil.FailErr(t, "create stray stage", os.MkdirAll(stage, 0o700))
		reg = f.reopen(t)
		engine := NewPromotionEngine(reg, nil)
		if _, err := engine.Cancel(t.Context(), f.projectID); err == nil {
			t.Fatal("cancel succeeded while all three folders existed")
		}
		p, err := reg.Get(t.Context(), f.projectID)
		testutil.FailErr(t, "get project", err)
		if p.LeftoverDraft != stage || !p.Promotion.CancelRequested {
			t.Fatalf("leftover=%q cancel_requested=%t", p.LeftoverDraft, p.Promotion.CancelRequested)
		}
		testutil.FailErr(t, "remove named copy", os.RemoveAll(stage))
		p, err = engine.Run(t.Context(), f.projectID)
		testutil.FailErr(t, "run continues cancel", err)
		if !p.IsDraft || p.Promotion != nil || p.LeftoverDraft != "" {
			t.Fatalf("canceled project = %#v", p)
		}
		gotID, err := fspath.EntryIdentity(f.destination)
		testutil.FailErr(t, "identify restored folder", err)
		if gotID != chosenID {
			t.Fatalf("restored identity = %q want %q", gotID, chosenID)
		}
	})

	t.Run("cut off cancel records cancel wish and stop and never finishes save", func(t *testing.T) {
		f, reg := newPromotionCrashFixture(t)
		_, err := NewPromotionEngine(&promotionWrites{Registry: reg, around: at(string(PromotionInstalled), true, crash)}, nil).Run(t.Context(), f.projectID)
		if !errors.Is(err, errPromotionCrash) {
			t.Fatalf("run error = %v want crash", err)
		}
		stage, _ := promotionPaths(f.projectID, f.destination)
		reg = f.reopen(t)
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
		p, err := reg.Get(t.Context(), f.projectID)
		testutil.FailErr(t, "get project", err)
		if p.Promotion == nil || !p.Promotion.CancelRequested || p.Promotion.RecoveryCode != PromotionRecoveryStepFailed || p.LeftoverDraft != stage {
			t.Fatalf("project after cut off cancel: promotion=%#v leftover=%q", p.Promotion, p.LeftoverDraft)
		}
		// A later Run continues the cancel and finishes it without promoting.
		p, err = NewPromotionEngine(reg, nil).Run(t.Context(), f.projectID)
		testutil.FailErr(t, "run continues cut off cancel", err)
		if !p.IsDraft || p.Promotion != nil || p.LeftoverDraft != "" {
			t.Fatalf("project after resumed cancel = %#v", p)
		}
	})

	t.Run("replaced or unverified reservation refuses cancel and preserves both paths and intent", testCancelRefusesReplacedReservation)
}

// testCancelRefusesReplacedReservation: a cancel never guesses which folder it reserved.
func testCancelRefusesReplacedReservation(t *testing.T) {
	f, reg := newPromotionCrashFixture(t)
	chosenID, err := fspath.EntryIdentity(f.destination)
	testutil.FailErr(t, "identify chosen folder", err)
	_, err = NewPromotionEngine(&promotionWrites{Registry: reg, around: at(string(PromotionInstalled), true, crash)}, nil).Run(t.Context(), f.projectID)
	if !errors.Is(err, errPromotionCrash) {
		t.Fatalf("run error = %v want crash", err)
	}
	_, reservation := promotionPaths(f.projectID, f.destination)
	testutil.FailErr(t, "delete installed copy", os.RemoveAll(f.destination))

	aside := reservation + ".original"
	testutil.FailErr(t, "move original reservation aside", os.Rename(reservation, aside))
	testutil.FailErr(t, "create stranger at reservation", os.MkdirAll(reservation, 0o700))
	strangerFile := filepath.Join(reservation, "stranger.txt")
	testutil.FailErr(t, "populate stranger", os.WriteFile(strangerFile, []byte("keep-stranger"), 0o600))

	reg = f.reopen(t)
	engine := NewPromotionEngine(reg, nil)
	_, err = engine.Cancel(t.Context(), f.projectID)
	if err == nil {
		t.Fatal("cancel succeeded after reservation was replaced by another folder")
	}
	if !strings.Contains(err.Error(), reservation) || !strings.Contains(err.Error(), f.destination) {
		t.Fatalf("cancel refusal error = %v, want both reservation %q and destination %q named", err, reservation, f.destination)
	}
	if got, readErr := os.ReadFile(strangerFile); readErr != nil || string(got) != "keep-stranger" {
		t.Fatalf("stranger folder at reservation was disturbed: content=%q err=%v", got, readErr)
	}
	if _, statErr := os.Lstat(f.destination); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("destination %s unexpectedly exists after refused cancel: %v", f.destination, statErr)
	}
	p, err := reg.Get(t.Context(), f.projectID)
	testutil.FailErr(t, "get project after refused cancel", err)
	if !p.IsDraft || p.Promotion == nil {
		t.Fatalf("intent was cleared after refused cancel: %#v", p)
	}

	// Restore the original folder to the reservation path, then verify a legacy
	// record without DestinationIdentity also refuses rather than guessing.
	testutil.FailErr(t, "remove stranger", os.RemoveAll(reservation))
	testutil.FailErr(t, "restore original reservation", os.Rename(aside, reservation))
	_, err = reg.db.ExecContext(t.Context(), `UPDATE project_promotions SET destination_identity = '' WHERE project_id = ?`, f.projectID)
	testutil.FailErr(t, "clear destination_identity", err)
	if _, err := engine.Cancel(t.Context(), f.projectID); err == nil {
		t.Fatal("cancel succeeded without stored destination identity")
	}
	if _, statErr := os.Lstat(f.destination); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("destination %s unexpectedly exists after legacy-identity refusal: %v", f.destination, statErr)
	}

	// With the stored identity and original reservation intact, Cancel restores it.
	_, err = reg.db.ExecContext(t.Context(), `UPDATE project_promotions SET destination_identity = ? WHERE project_id = ?`, chosenID, f.projectID)
	testutil.FailErr(t, "restore destination_identity", err)
	p, err = engine.Cancel(t.Context(), f.projectID)
	testutil.FailErr(t, "cancel with original reservation", err)
	if !p.IsDraft || p.Promotion != nil || p.LeftoverDraft != "" {
		t.Fatalf("canceled project = %#v", p)
	}
	gotID, err := fspath.EntryIdentity(f.destination)
	testutil.FailErr(t, "identify restored folder", err)
	if !fspath.SameEntryAcrossRestart(chosenID, gotID) {
		t.Fatalf("restored identity = %q want %q", gotID, chosenID)
	}
}

func TestPromotionPathExistsReturnsInspectionError(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	testutil.FailErr(t, "write file", os.WriteFile(file, nil, 0o600))

	exists, err := promotionPathExists(filepath.Join(file, "child"))
	if err == nil {
		t.Fatal("expected path inspection error")
	}
	if exists {
		t.Fatal("unreadable path reported as present")
	}
}

func TestPromotionAllowsDestinationUnderPreviouslyRestrictedDirectories(t *testing.T) {
	home := t.TempDir()
	cfgDir := filepath.Join(home, ".config", "paintedwolf")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LYCAON_CONFIG_DIR", cfgDir)

	destinations := []string{
		filepath.Join(home, ".config", "promoted-config-project"),
		filepath.Join(home, ".ssh", "promoted-ssh-project"),
		filepath.Join(cfgDir, "promoted-device-config-project"),
	}
	ctx := t.Context()
	reg := newProjectRegistry(t)
	engine := NewPromotionEngine(reg, nil)

	for _, dest := range destinations {
		testutil.FailErr(t, "mkdir destination", os.MkdirAll(dest, 0o700))
		draft, err := reg.Create(ctx, CreateParams{Draft: true})
		testutil.FailErr(t, "create draft", err)
		testutil.FailErr(t, "write draft file", os.WriteFile(filepath.Join(draft.Roots[0].Path, "note.txt"), []byte("promoted"), 0o600))

		if _, err := engine.Create(ctx, draft.ID, dest, false); err != nil {
			t.Fatalf("engine.Create(%q): %v", dest, err)
		}
		promoted, err := engine.Run(ctx, draft.ID)
		if err != nil {
			t.Fatalf("engine.Run(%q): %v", dest, err)
		}
		if promoted.IsDraft || len(promoted.Roots) != 1 || promoted.Roots[0].Kind != RootKindAttached {
			t.Fatalf("unexpected promoted project for %q: %#v", dest, promoted)
		}
	}
}

func assertCanceledDraft(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) {
	t.Helper()
	p, err := reg.Get(t.Context(), f.projectID)
	testutil.FailErr(t, "get project", err)
	if !p.IsDraft || p.Promotion != nil || p.LeftoverDraft != "" {
		t.Fatalf("expected canceled draft without leftover, got isDraft=%t promotion=%#v leftover=%q", p.IsDraft, p.Promotion, p.LeftoverDraft)
	}
	empty, err := dirIsEmpty(f.destination)
	testutil.FailErr(t, "check destination empty", err)
	if !empty {
		t.Fatalf("chosen folder %q not restored empty", f.destination)
	}
	stage, reservation := promotionPaths(f.projectID, f.destination)
	for _, pth := range []string{stage, reservation} {
		exists, err := promotionPathExists(pth)
		testutil.FailErr(t, "stat promotion path", err)
		if exists {
			t.Fatalf("unexpected leftover promotion path %q", pth)
		}
	}
}

func assertCancelRefusedCommitted(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry, err error) {
	t.Helper()
	if !errors.Is(err, ErrPromotionPhase) {
		t.Fatalf("cancel at committed error = %v want ErrPromotionPhase", err)
	}
	p, getErr := reg.Get(t.Context(), f.projectID)
	testutil.FailErr(t, "get project", getErr)
	if p.IsDraft || p.Promotion == nil || p.Promotion.Phase != PromotionCommitted || p.Promotion.CancelRequested {
		t.Fatalf("committed project altered by cancel: isDraft=%t promotion=%#v", p.IsDraft, p.Promotion)
	}
	done, runErr := NewPromotionEngine(reg, nil).Run(t.Context(), f.projectID)
	testutil.FailErr(t, "finish committed cleanup", runErr)
	if done.IsDraft || done.Promotion != nil {
		t.Fatalf("project after committed cleanup = %#v", done)
	}
}

// stopPromotionAt runs the promotion until it crashes before or after a write.
func stopPromotionAt(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry, write string, written bool) {
	t.Helper()
	_, err := NewPromotionEngine(&promotionWrites{Registry: reg, around: at(write, written, crash)}, nil).Run(t.Context(), f.projectID)
	if !errors.Is(err, errPromotionCrash) {
		t.Fatalf("run to %s (written=%t): error = %v want crash", write, written, err)
	}
}

// TestCancelAtEveryStoredStep verifies what Cancel does before, during, after,
// and after a restart for every stored promotion phase (queued, staged,
// installed, committed).
func TestCancelAtEveryStoredStep(t *testing.T) {
	const (
		cancel         = iota // Cancel in the same process.
		restartCancel         // Restart, then Cancel.
		requestRestart        // Record the request, restart, then Run.
	)
	staged, installed, committed := string(PromotionStaged), string(PromotionInstalled), string(PromotionCommitted)
	for _, tc := range []struct {
		name    string
		write   string
		written bool
		how     int
		refused bool
	}{
		{name: "queued/during", write: staged},
		{name: "queued/after", write: staged, written: true},
		{name: "queued/after_restart", write: staged, how: requestRestart},
		{name: "staged/before", write: staged, written: true},
		{name: "staged/during", write: installed},
		{name: "staged/after", write: installed, written: true},
		{name: "staged/after_restart", write: installed, how: requestRestart},
		{name: "installed/before", write: installed, written: true},
		{name: "installed/after", write: committed, written: true, refused: true},
		{name: "installed/after_restart", write: installed, written: true, how: requestRestart},
		{name: "committed/before", write: committed, written: true, refused: true},
		{name: "committed/during", write: writeIntentDeleted, refused: true},
		{name: "committed/after_restart", write: committed, written: true, how: restartCancel, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			stopPromotionAt(t, f, reg, tc.write, tc.written)
			if tc.how == requestRestart {
				_, err := reg.RequestPromotionCancel(t.Context(), f.projectID)
				testutil.FailErr(t, "record cancel", err)
			}
			if tc.how != cancel {
				reg = f.reopen(t)
			}
			engine := NewPromotionEngine(reg, nil)
			end := engine.Cancel
			if tc.how == requestRestart {
				end = engine.Run
			}
			_, err := end(t.Context(), f.projectID)
			if tc.refused {
				assertCancelRefusedCommitted(t, f, reg, err)
				return
			}
			testutil.FailErr(t, "cancel", err)
			assertCanceledDraft(t, f, reg)
		})
	}

	t.Run("queued/before", func(t *testing.T) {
		f, reg := newPromotionCrashFixture(t)
		reg.SetPromotionOutcome(f.projectID, PromotionOutcome{WaitingFor: PromotionWaitChat})
		_, err := NewPromotionEngine(reg, nil).Cancel(t.Context(), f.projectID)
		testutil.FailErr(t, "cancel queued before stage", err)
		assertCanceledDraft(t, f, reg)
	})
	t.Run("installed/during", func(t *testing.T) {
		f, reg := newPromotionCrashFixture(t)
		stopPromotionAt(t, f, reg, committed, false)
		_, err := reg.RequestPromotionCancel(t.Context(), f.projectID)
		testutil.FailErr(t, "record cancel before commit", err)
		if _, commitErr := reg.CommitPromotion(t.Context(), f.projectID, "id"); !errors.Is(commitErr, ErrPromotionPhase) {
			t.Fatalf("commit after cancel request error = %v want ErrPromotionPhase", commitErr)
		}
		_, err = NewPromotionEngine(reg, nil).Cancel(t.Context(), f.projectID)
		testutil.FailErr(t, "finish installed cancel", err)
		assertCanceledDraft(t, f, reg)
	})
	t.Run("committed/after", func(t *testing.T) {
		f, reg := newPromotionCrashFixture(t)
		_, err := NewPromotionEngine(reg, nil).Run(t.Context(), f.projectID)
		testutil.FailErr(t, "complete promotion", err)
		if _, err := NewPromotionEngine(reg, nil).Cancel(t.Context(), f.projectID); !errors.Is(err, ErrPromotionNotFound) {
			t.Fatalf("cancel after cleanup error = %v want ErrPromotionNotFound", err)
		}
	})
}

func TestCancelWaitingPromotionClearsWaitingOutcomeWhenPreparedCopyChanged(t *testing.T) {
	f, reg := newPromotionCrashFixture(t)
	stopPromotionAt(t, f, reg, string(PromotionStaged), true)
	stage, _ := promotionPaths(f.projectID, f.destination)
	testutil.FailErr(t, "modify prepared copy", os.WriteFile(filepath.Join(stage, "user.txt"), []byte("keep"), 0o600))
	reg.SetPromotionOutcome(f.projectID, PromotionOutcome{WaitingFor: PromotionWaitChat})
	if _, err := NewPromotionEngine(reg, nil).Cancel(t.Context(), f.projectID); err == nil {
		t.Fatal("cancel accepted modified prepared copy")
	}
	p, err := reg.Get(t.Context(), f.projectID)
	testutil.FailErr(t, "get project", err)
	if p.Promotion == nil {
		t.Fatal("expected promotion to remain until modified prepared copy is removed")
	}
	if p.Promotion.Outcome.WaitingFor != PromotionWaitNone {
		t.Fatalf("waiting_for = %q want empty after cancel request", p.Promotion.Outcome.WaitingFor)
	}
	if !p.Promotion.CancelRequested || p.Promotion.RecoveryCode != PromotionRecoveryStepFailed || p.LeftoverDraft != stage {
		t.Fatalf("promotion = %#v leftover = %q want cancel_requested=true recovery_code=step_failed leftover=%q", p.Promotion, p.LeftoverDraft, stage)
	}
}
