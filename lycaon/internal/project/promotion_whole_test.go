package project

import (
	"errors"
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

// N497 & N509: after commit, the draft must not be removed unless the saved
// folder still matches the recorded manifest digest (not merely non-empty).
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
				f, draft := newCommittedSave(t, moved)
				undo, err := tc.take(f)
				t.Cleanup(func() { _ = undo() })
				testutil.FailErr(t, "damage saved folder", err)

				_, err = f.recover(t)
				var stepErr *PromotionStepError
				if !errors.As(err, &stepErr) || stepErr.Code != PromotionRecoveryCleanupFailed {
					t.Fatalf("recovery error = %v want %s", err, PromotionRecoveryCleanupFailed)
				}
				if digest, err := workspace.TreeSHA256(t.Context(), draft); err != nil || digest != f.digest {
					t.Fatalf("draft was removed or modified: digest %q want %q err=%v", digest, f.digest, err)
				}
				if got := f.leftover(t); !SamePath(got, draft) {
					t.Fatalf("leftover draft = %q want %q", got, draft)
				}

				testutil.FailErr(t, "restore saved folder", undo())
				f.restart(t)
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

func (f *swapOnRenameFiles) Rename(from, to string) error {
	if !f.swapped && filepath.Clean(from) == filepath.Clean(f.reservationPath) {
		f.swapped = true
		if err := f.swap(); err != nil {
			return err
		}
	}
	return f.diskPromotionFiles.Rename(from, to)
}

func (f *swapOnRenameFiles) MoveDraft(from, to, identity string) error {
	if !f.swapped && filepath.Clean(from) == filepath.Clean(f.reservationPath) {
		f.swapped = true
		if err := f.swap(); err != nil {
			return err
		}
	}
	return f.diskPromotionFiles.MoveDraft(from, to, identity)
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
