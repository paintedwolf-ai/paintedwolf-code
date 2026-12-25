package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	testutil.FailErr(t, "copy stage", workspace.CopyTreeExact(ctx, promotion.SourcePath, promotion.StagePath))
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
					if _, err := os.Lstat(f.destination); err != nil && !recorded {
						// An install that stopped between its renames leaves the same folders.
						stage, _ := promotionPaths(f.projectID, f.destination)
						added = filepath.Join(stage, "added.txt")
					}
					if _, err := engine.Cancel(t.Context(), f.projectID); err == nil {
						t.Fatal("cancel accepted a changed folder")
					}
					if got, err := os.ReadFile(added); err != nil || string(got) != "added" {
						t.Fatalf("added file = %q err=%v", got, err)
					}
					testutil.FailErr(t, "take the added file away", os.Remove(added))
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

// A cancel that refuses a changed copy leaves every folder where the interrupted
// install left it, and goes on once the copy is as it was.
func TestRefusedCancelLeavesAnInterruptedInstallInPlace(t *testing.T) {
	for _, tc := range []struct {
		name        string
		interrupted func(stage, reservation, destination string) error
	}{
		{name: "chosen folder reserved", interrupted: func(_, reservation, destination string) error {
			return os.Rename(destination, reservation)
		}},
		{name: "workspace installed", interrupted: func(stage, reservation, destination string) error {
			return errors.Join(os.Rename(destination, reservation), os.Rename(stage, destination))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			_, err := NewPromotionEngine(&promotionWrites{Registry: reg, around: at(string(PromotionStaged), true, crash)}, nil).Run(t.Context(), f.projectID)
			if !errors.Is(err, errPromotionCrash) {
				t.Fatalf("run error = %v want crash", err)
			}
			stage, reservation := promotionPaths(f.projectID, f.destination)
			places := []string{stage, reservation, f.destination}
			testutil.FailErr(t, "save into the copy", os.WriteFile(filepath.Join(stage, "added.txt"), []byte("added"), 0o600))
			testutil.FailErr(t, "interrupt the install", tc.interrupted(stage, reservation, f.destination))
			before := make(map[string]string)
			for _, place := range places {
				before[place], _ = fspath.EntryIdentity(place)
			}
			reg = f.reopen(t)
			engine := NewPromotionEngine(reg, nil)
			if _, err := engine.Cancel(t.Context(), f.projectID); err == nil {
				t.Fatal("cancel accepted a changed copy")
			}
			named := ""
			if before[f.destination] == "" {
				named = stage
			}
			one, err := reg.Get(t.Context(), f.projectID)
			testutil.FailErr(t, "read project", err)
			all, err := reg.List(t.Context())
			testutil.FailErr(t, "list projects", err)
			for _, p := range []Project{*one, all[0]} {
				if p.LeftoverDraft != named || p.Promotion.RecoveryCode != PromotionRecoveryStepFailed {
					t.Errorf("project names %q (%s), want %q", p.LeftoverDraft, p.Promotion.RecoveryCode, named)
				}
			}
			for _, place := range places {
				after, _ := fspath.EntryIdentity(place)
				if after != before[place] {
					t.Errorf("%s holds folder %q, want %q", place, after, before[place])
				}
				if err := os.Remove(filepath.Join(place, "added.txt")); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("take the added file away: %v", err)
				}
			}
			p, err := engine.Cancel(t.Context(), f.projectID)
			testutil.FailErr(t, "cancel", err)
			if empty, err := dirIsEmpty(f.destination); !p.IsDraft || p.Promotion != nil || p.LeftoverDraft != "" || err != nil || !empty {
				t.Fatalf("canceled project = %#v, chosen folder empty = %t, %v", p, empty, err)
			}
		})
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
