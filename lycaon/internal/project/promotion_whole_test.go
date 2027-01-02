package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

// N497 & N509: after commit, if the saved folder is still the right folder but
// its manifest differs (for example after work in the saved folder), cleanup
// keeps the draft intact, ends the save cleanly, and names the draft via
// LeftoverDraft so the save does not stay stuck across restarts.
func TestDraftStaysWhenSavedFolderManifestDiffers(t *testing.T) {
	aside := func(f *promotionCrashFixture) string { return f.destination + ".aside" }
	for _, tc := range []struct {
		name string
		take func(f *promotionCrashFixture) (undo func() error, err error)
	}{
		{"only a new git folder", func(f *promotionCrashFixture) (func() error, error) {
			entries, err := os.ReadDir(f.destination)
			errs := []error{err, os.Mkdir(aside(f), 0o700)}
			for _, entry := range entries {
				errs = append(errs, os.Rename(filepath.Join(f.destination, entry.Name()), filepath.Join(aside(f), entry.Name())))
			}
			gitDir := filepath.Join(f.destination, ".git")
			errs = append(errs, os.Mkdir(gitDir, 0o700), os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600))
			return func() error {
				var undoErrs []error
				undoErrs = append(undoErrs, os.RemoveAll(gitDir))
				for _, entry := range entries {
					undoErrs = append(undoErrs, os.Rename(filepath.Join(aside(f), entry.Name()), filepath.Join(f.destination, entry.Name())))
				}
				return errors.Join(undoErrs...)
			}, errors.Join(errs...)
		}},
		{"missing one file", func(f *promotionCrashFixture) (func() error, error) {
			orig := filepath.Join(f.destination, "idea.txt")
			backup := aside(f)
			return func() error {
				return os.Rename(backup, orig)
			}, os.Rename(orig, backup)
		}},
	} {
		for _, moved := range []bool{false, true} {
			name := tc.name + "/draft in its place"
			if moved {
				name = tc.name + "/draft moved aside"
			}
			t.Run(name, func(t *testing.T) {
				f, _ := newCommittedSave(t, moved)
				undo, err := tc.take(f)
				t.Cleanup(func() { _ = undo() })
				testutil.FailErr(t, "change saved folder", err)

				p, err := f.recover(t)
				testutil.FailErr(t, "finish committed save with changed saved folder", err)
				kept := promotedDraftRemovalPath(f.source)
				if p.IsDraft || p.Promotion != nil || !SamePath(p.LeftoverDraft, kept) {
					t.Fatalf("recovered project: isDraft=%t promotion=%#v leftover=%q want %q", p.IsDraft, p.Promotion, p.LeftoverDraft, kept)
				}
				if digest, err := workspace.TreeSHA256(t.Context(), kept); err != nil || digest != f.digest {
					t.Fatalf("draft was removed or modified: digest %q want %q err=%v", digest, f.digest, err)
				}
				if got := f.leftover(t); !SamePath(got, kept) {
					t.Fatalf("leftover draft = %q want %q", got, kept)
				}

				reopened := f.reopen(t)
				if _, err := NewPromotionEngine(reopened, nil).Run(t.Context(), f.projectID); !errors.Is(err, ErrPromotionNotFound) {
					t.Fatalf("run after restart error = %v want ErrPromotionNotFound", err)
				}
				afterRestart, err := reopened.Get(t.Context(), f.projectID)
				testutil.FailErr(t, "get project after restart", err)
				if afterRestart.IsDraft || afterRestart.Promotion != nil || !SamePath(afterRestart.LeftoverDraft, kept) {
					t.Fatalf("after restart: isDraft=%t promotion=%#v leftover=%q want %q", afterRestart.IsDraft, afterRestart.Promotion, afterRestart.LeftoverDraft, kept)
				}
				testutil.FailErr(t, "remove kept draft", os.RemoveAll(kept))
				if got := f.leftover(t); got != "" {
					t.Fatalf("leftover draft = %q after removal", got)
				}
			})
		}
	}
}

// N588: a destination folder with a long basename (near NAME_MAX) must save
// and cancel without exceeding NAME_MAX for sibling work paths.
func TestPromotionLongDestinationFolderName(t *testing.T) {
	longName := strings.Repeat("a", 220)
	t.Run("save", func(t *testing.T) {
		ctx := t.Context()
		t.Setenv(configdir.EnvConfigDir, t.TempDir())
		reg := newProjectRegistry(t)
		draft, err := reg.Create(ctx, CreateParams{Draft: true})
		testutil.FailErr(t, "create draft", err)
		testutil.FailErr(t, "seed draft", os.WriteFile(filepath.Join(draft.Roots[0].Path, "hello.txt"), []byte("hello"), 0o600))

		dest := filepath.Join(t.TempDir(), longName)
		testutil.FailErr(t, "mkdir long dest", os.Mkdir(dest, 0o700))

		engine := NewPromotionEngine(reg, nil)
		promo, err := engine.Create(ctx, draft.ID, dest, false)
		testutil.FailErr(t, "create promotion", err)
		if len(filepath.Base(promo.StagePath)) > 255 || len(filepath.Base(promo.ReservationPath)) > 255 {
			t.Fatalf("work path basenames exceed NAME_MAX: stage=%d reservation=%d",
				len(filepath.Base(promo.StagePath)), len(filepath.Base(promo.ReservationPath)))
		}
		saved, err := engine.Run(ctx, draft.ID)
		testutil.FailErr(t, "run promotion", err)
		if saved.IsDraft || saved.Promotion != nil {
			t.Fatalf("expected completed promotion, got isDraft=%v promo=%+v", saved.IsDraft, saved.Promotion)
		}
		data, err := os.ReadFile(filepath.Join(dest, "hello.txt"))
		testutil.FailErr(t, "read saved file", err)
		if string(data) != "hello" {
			t.Fatalf("saved content = %q want hello", string(data))
		}
	})

	t.Run("cancel", func(t *testing.T) {
		ctx := t.Context()
		t.Setenv(configdir.EnvConfigDir, t.TempDir())
		reg := newProjectRegistry(t)
		draft, err := reg.Create(ctx, CreateParams{Draft: true})
		testutil.FailErr(t, "create draft", err)
		testutil.FailErr(t, "seed draft", os.WriteFile(filepath.Join(draft.Roots[0].Path, "hello.txt"), []byte("hello"), 0o600))

		dest := filepath.Join(t.TempDir(), longName)
		testutil.FailErr(t, "mkdir long dest", os.Mkdir(dest, 0o700))

		engine := NewPromotionEngine(reg, nil)
		_, err = engine.Create(ctx, draft.ID, dest, false)
		testutil.FailErr(t, "create promotion", err)
		canceled, err := engine.Cancel(ctx, draft.ID)
		testutil.FailErr(t, "cancel promotion", err)
		if !canceled.IsDraft || canceled.Promotion != nil {
			t.Fatalf("expected canceled draft, got isDraft=%v promo=%+v", canceled.IsDraft, canceled.Promotion)
		}
	})
}

// N700: two projects saving to the same empty folder at once must not let the
// second move the first's installed project into its own reservation.
func TestConcurrentPromotionsToSameEmptyFolder(t *testing.T) {
	t.Run("two concurrent saves", func(t *testing.T) {
		ctx := t.Context()
		t.Setenv(configdir.EnvConfigDir, t.TempDir())
		reg := newProjectRegistry(t)
		dest := t.TempDir()

		draftA, err := reg.Create(ctx, CreateParams{Draft: true})
		testutil.FailErr(t, "create draft A", err)
		draftB, err := reg.Create(ctx, CreateParams{Draft: true})
		testutil.FailErr(t, "create draft B", err)
		testutil.FailErr(t, "write A", os.WriteFile(filepath.Join(draftA.Roots[0].Path, "owner.txt"), []byte("A"), 0o600))
		testutil.FailErr(t, "write B", os.WriteFile(filepath.Join(draftB.Roots[0].Path, "owner.txt"), []byte("B"), 0o600))

		engineA := NewPromotionEngine(reg, nil)
		engineB := NewPromotionEngine(reg, nil)
		_, err = engineA.Create(ctx, draftA.ID, dest, false)
		testutil.FailErr(t, "create promo A", err)
		_, err = engineB.Create(ctx, draftB.ID, dest, false)
		testutil.FailErr(t, "create promo B", err)

		// Stage both first so both enter install at the same instant.
		_, err = NewPromotionEngine(&promotionWrites{Registry: reg, around: at(string(PromotionStaged), true, crash)}, nil).Run(ctx, draftA.ID)
		if !errors.Is(err, errPromotionCrash) {
			t.Fatalf("stage A error = %v want crash", err)
		}
		_, err = NewPromotionEngine(&promotionWrites{Registry: reg, around: at(string(PromotionStaged), true, crash)}, nil).Run(ctx, draftB.ID)
		if !errors.Is(err, errPromotionCrash) {
			t.Fatalf("stage B error = %v want crash", err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		var errA, errB error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, errA = engineA.Run(ctx, draftA.ID)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, errB = engineB.Run(ctx, draftB.ID)
		}()
		close(start)
		wg.Wait()

		succeeded := 0
		if errA == nil {
			succeeded++
		}
		if errB == nil {
			succeeded++
		}
		if succeeded != 1 {
			t.Fatalf("expected exactly 1 save to succeed, got %d (errA=%v, errB=%v)", succeeded, errA, errB)
		}
		winnerID, loserID, wantOwner := draftA.ID, draftB.ID, "A"
		if errB == nil {
			winnerID, loserID, wantOwner = draftB.ID, draftA.ID, "B"
		}
		gotOwner, err := os.ReadFile(filepath.Join(dest, "owner.txt"))
		testutil.FailErr(t, "read dest owner", err)
		if string(gotOwner) != wantOwner {
			t.Fatalf("dest owner = %q want %q", string(gotOwner), wantOwner)
		}
		winner, err := reg.Get(ctx, winnerID)
		testutil.FailErr(t, "get winner", err)
		if winner.IsDraft || winner.Promotion != nil {
			t.Fatalf("winner should be saved: isDraft=%v promo=%+v", winner.IsDraft, winner.Promotion)
		}
		loser, err := reg.Get(ctx, loserID)
		testutil.FailErr(t, "get loser", err)
		if !loser.IsDraft {
			t.Fatalf("loser should still be a draft")
		}
	})

	t.Run("empty winner changes destination identity before loser installs", func(t *testing.T) {
		ctx := t.Context()
		t.Setenv(configdir.EnvConfigDir, t.TempDir())
		reg := newProjectRegistry(t)
		dest := t.TempDir()

		// Empty draft A and non-empty draft B both target dest.
		draftA, err := reg.Create(ctx, CreateParams{Draft: true})
		testutil.FailErr(t, "create draft A", err)
		draftB, err := reg.Create(ctx, CreateParams{Draft: true})
		testutil.FailErr(t, "create draft B", err)
		testutil.FailErr(t, "write B", os.WriteFile(filepath.Join(draftB.Roots[0].Path, "b.txt"), []byte("B"), 0o600))

		engine := NewPromotionEngine(reg, nil)
		_, err = engine.Create(ctx, draftA.ID, dest, false)
		testutil.FailErr(t, "create promo A", err)
		_, err = engine.Create(ctx, draftB.ID, dest, false)
		testutil.FailErr(t, "create promo B", err)

		// A finishes completely (dest is now A's empty folder, new inode!).
		_, err = engine.Run(ctx, draftA.ID)
		testutil.FailErr(t, "run promo A", err)

		// B MUST fail because dest no longer has B's recorded DestinationIdentity!
		_, err = engine.Run(ctx, draftB.ID)
		if err == nil {
			t.Fatal("second promotion succeeded over first project's empty folder")
		}
		if _, statErr := os.Stat(filepath.Join(dest, "b.txt")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("loser's files appeared in winner's folder: err=%v", statErr)
		}
	})
}

// swapOnRenameFiles swaps ReservationPath with an unrelated folder right before
// the rename into DestinationPath, simulating a concurrent filesystem swap.
type swapOnRenameFiles struct {
	diskPromotionFiles
	reservationPath string
	swapped         bool
	swap            func() error
}

func (f *swapOnRenameFiles) RenameGuarded(from, to, identity string) error {
	if !f.swapped && filepath.Clean(from) == filepath.Clean(f.reservationPath) {
		f.swapped = true
		if err := f.swap(); err != nil {
			return err
		}
	}
	return f.diskPromotionFiles.RenameGuarded(from, to, identity)
}

// N685: canceling a stopped save must not move an impostor folder at
// ReservationPath into DestinationPath even if swapped after pre-check.
func TestCancelRefusesSwappedReservationDuringRollback(t *testing.T) {
	ctx := t.Context()
	f, reg := newPromotionCrashFixture(t)
	_, err := NewPromotionEngine(&promotionWrites{Registry: reg, around: at(string(PromotionInstalled), true, crash)}, nil).Run(ctx, f.projectID)
	if !errors.Is(err, errPromotionCrash) {
		t.Fatalf("install run error = %v want crash", err)
	}
	promo, err := reg.GetPromotion(ctx, f.projectID)
	testutil.FailErr(t, "get promotion", err)
	impostor := filepath.Join(t.TempDir(), "impostor")
	testutil.FailErr(t, "mkdir impostor", os.Mkdir(impostor, 0o700))
	testutil.FailErr(t, "write impostor file", os.WriteFile(filepath.Join(impostor, "evil.txt"), []byte("evil"), 0o600))
	impostorID, err := fspath.EntryIdentity(impostor)
	testutil.FailErr(t, "impostor identity", err)

	aside := promo.ReservationPath + ".real"
	engine := NewPromotionEngine(reg, nil)
	engine.files = &swapOnRenameFiles{
		reservationPath: promo.ReservationPath,
		swap: func() error {
			return errors.Join(os.Rename(promo.ReservationPath, aside), os.Rename(impostor, promo.ReservationPath))
		},
	}
	_, err = engine.Cancel(ctx, f.projectID)
	if err == nil {
		t.Fatal("Cancel succeeded after ReservationPath was swapped with an unrelated folder")
	}
	if destID, idErr := fspath.EntryIdentity(promo.DestinationPath); idErr == nil && fspath.SameEntryAcrossRestart(impostorID, destID) {
		t.Fatal("impostor folder was moved into DestinationPath")
	}
}

// N686: if a file appears in the reservation folder after commit, cleanup must
// report cleanup_failed (not destination_not_empty) and name the reservation folder.
func TestCleanupNonEmptyReservationReportsCleanupFailedAndNamesFolder(t *testing.T) {
	ctx := t.Context()
	f, _ := newCommittedSave(t, false)
	reg := f.reopen(t)
	promo, err := reg.GetPromotion(ctx, f.projectID)
	testutil.FailErr(t, "get promotion", err)
	testutil.FailErr(t, "drop file into reservation", os.WriteFile(filepath.Join(promo.ReservationPath, "stray.txt"), []byte("stray"), 0o600))

	_, err = f.recover(t)
	if errors.Is(err, ErrPromotionDestinationNotEmpty) {
		t.Fatalf("cleanup returned misleading ErrPromotionDestinationNotEmpty: %v", err)
	}
	var stepErr *PromotionStepError
	if !errors.As(err, &stepErr) || stepErr.Code != PromotionRecoveryCleanupFailed {
		t.Fatalf("cleanup error = %v want %s", err, PromotionRecoveryCleanupFailed)
	}
	if !strings.Contains(err.Error(), promo.ReservationPath) {
		t.Fatalf("cleanup error %q does not name reservation folder %q", err.Error(), promo.ReservationPath)
	}
	if got := f.leftover(t); !SamePath(got, promo.ReservationPath) {
		t.Fatalf("leftover draft = %q want reservation folder %q", got, promo.ReservationPath)
	}
}

// N588: folders with pre-update .paintedwolf-promote-<id>.stage/.reservation
// names recorded in SQLite and still on disk must finish or cancel cleanly.
func TestPromotionLegacyWorkPathsRecoverAndCancel(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		name := "finish"
		if cancel {
			name = "cancel"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f, reg := newPromotionCrashFixture(t)
			// Stage first so a prepared copy exists on disk.
			_, err := NewPromotionEngine(&promotionWrites{Registry: reg, around: at(string(PromotionStaged), true, crash)}, nil).Run(ctx, f.projectID)
			if !errors.Is(err, errPromotionCrash) {
				t.Fatalf("stage run error = %v want crash", err)
			}
			promo, err := reg.GetPromotion(ctx, f.projectID)
			testutil.FailErr(t, "get promotion", err)

			// Rewrite stage_path/reservation_path on disk and in SQLite to legacy names.
			oldStage, oldReservation := legacyPromotionPaths(f.projectID, f.destination)
			testutil.FailErr(t, "rename stage to legacy", os.Rename(promo.StagePath, oldStage))
			_, err = f.store.ExecContext(ctx,
				`UPDATE project_promotions SET stage_path = ?, reservation_path = ? WHERE project_id = ?`,
				oldStage, oldReservation, f.projectID,
			)
			testutil.FailErr(t, "update promotion to legacy paths", err)
			// Rewrite stage manifest/state files so they reference the legacy stage path as they would pre-update.
			for _, fname := range []string{stageManifestFilename, stageStateFilename} {
				p := stageFilePath(promo, fname)
				raw, readErr := os.ReadFile(p)
				if readErr == nil {
					updated := strings.ReplaceAll(string(raw), promo.StagePath, oldStage)
					testutil.FailErr(t, "update "+fname, os.WriteFile(p, []byte(updated), 0o600))
				}
			}

			reopened := f.reopen(t)
			engine := NewPromotionEngine(reopened, nil)
			if cancel {
				p, err := engine.Cancel(ctx, f.projectID)
				testutil.FailErr(t, "cancel legacy promotion", err)
				if !p.IsDraft || p.Promotion != nil {
					t.Fatalf("expected canceled draft, got isDraft=%v promo=%+v", p.IsDraft, p.Promotion)
				}
				if _, err := os.Lstat(oldStage); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("legacy stage remains after cancel: %v", err)
				}
				return
			}
			p, err := engine.Run(ctx, f.projectID)
			testutil.FailErr(t, "finish legacy promotion", err)
			f.requireInstalled(t, p)
			for _, leftover := range []string{f.source, oldStage, oldReservation} {
				if _, err := os.Lstat(leftover); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("legacy path %s remains after finish: %v", leftover, err)
				}
			}
		})
	}
}

// crashAfterNthFiles fails right after the Nth filesystem operation completes,
// simulating a crash between every adjacent pair of disk and store steps.
type crashAfterNthFiles struct {
	diskPromotionFiles
	count  int
	target int
}

func (f *crashAfterNthFiles) hit() error {
	f.count++
	if f.count == f.target {
		return errPromotionCrash
	}
	return nil
}

func (f *crashAfterNthFiles) FlushTree(ctx context.Context, path string) error {
	if err := f.diskPromotionFiles.FlushTree(ctx, path); err != nil {
		return err
	}
	return f.hit()
}

func (f *crashAfterNthFiles) FlushFolder(path string) error {
	if err := f.diskPromotionFiles.FlushFolder(path); err != nil {
		return err
	}
	return f.hit()
}

func (f *crashAfterNthFiles) RenameGuarded(from, to, identity string) error {
	if err := f.diskPromotionFiles.RenameGuarded(from, to, identity); err != nil {
		return err
	}
	return f.hit()
}

// Decision 066 #3: crashing between every pair of filesystem steps must recover
// cleanly to the exact installed tree with no leftover work paths.
func TestPromotionRecoversFromCrashBetweenEveryPairOfSteps(t *testing.T) {
	// Measure total disk steps in a clean save.
	f0, reg0 := newPromotionCrashFixture(t)
	counter := &crashAfterNthFiles{}
	e0 := NewPromotionEngine(reg0, nil)
	e0.files = counter
	_, err := e0.Run(t.Context(), f0.projectID)
	testutil.FailErr(t, "baseline run", err)
	total := counter.count
	if total < 5 {
		t.Fatalf("expected at least 5 filesystem steps in a full save, got %d", total)
	}
	for step := 1; step <= total; step++ {
		t.Run(fmt.Sprintf("after_disk_step_%d", step), func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			engine := NewPromotionEngine(reg, nil)
			engine.files = &crashAfterNthFiles{target: step}
			_, err := engine.Run(t.Context(), f.projectID)
			if !errors.Is(err, errPromotionCrash) {
				t.Fatalf("step %d: run error = %v want crash", step, err)
			}
			f.restart(t)
		})
	}
}
