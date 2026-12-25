package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

type preparedCopyMutation int

const (
	copyUnchanged preparedCopyMutation = iota
	copyFileAdded
	copyFileEdited
)

func (m preparedCopyMutation) String() string {
	switch m {
	case copyFileAdded:
		return "file_added"
	case copyFileEdited:
		return "file_edited"
	default:
		return "unchanged"
	}
}

type promotionMatrixAction int

const (
	actionCancel promotionMatrixAction = iota
	actionRunAgain
	actionStartAgain
)

func (a promotionMatrixAction) String() string {
	switch a {
	case actionRunAgain:
		return "run_again"
	case actionStartAgain:
		return "start_again"
	default:
		return "cancel"
	}
}

// TestPromotionCrashAndCancelMatrix checks every stored phase across
// interruptions before and after each file step and row write, with the
// prepared copy unchanged, with a user file added, and with a file edited,
// followed by cancel, run again, and start again.
//
// Invariants held in every cell:
//   - No user file is ever lost.
//   - The chosen folder is either in place or a stored promotion row knows
//     where its reservation lies.
//   - Unchanged interrupted copies never block canceling or resuming.
//   - Modified copies are preserved and named by LeftoverDraft until cleared.
func TestPromotionCrashAndCancelMatrix(t *testing.T) {
	type interruption struct {
		name            string
		initGit         bool
		committed       bool
		cancelRequested bool
		// setup leaves the store and filesystem at this interruption point and
		// returns the path where the prepared copy currently lives (or "" if
		// no copy exists yet on disk).
		setup func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) (copyDir string)
	}

	stagePathOf := func(f *promotionCrashFixture) string {
		stage, _ := promotionPaths(f.projectID, f.destination)
		return stage
	}
	reservationPathOf := func(f *promotionCrashFixture) string {
		_, reservation := promotionPaths(f.projectID, f.destination)
		return reservation
	}

	interruptions := []interruption{
		{
			name: "queued/before_stage",
			setup: func(_ *testing.T, _ *promotionCrashFixture, _ *SQLRegistry) string {
				return ""
			},
		},
		{
			name: "queued/half_finished_copy",
			setup: func(t *testing.T, f *promotionCrashFixture, _ *SQLRegistry) string {
				stage := stagePathOf(f)
				testutil.FailErr(t, "create partial stage dir", os.MkdirAll(stage, 0o700))
				testutil.FailErr(t, "copy one draft file", os.WriteFile(filepath.Join(stage, "idea.txt"), []byte("idea"), 0o600))
				return stage
			},
		},
		{
			name: "queued/complete_copy_before_staged_write",
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionStaged), false)
				return stagePathOf(f)
			},
		},
		{
			name:    "queued/complete_copy_with_init_git_before_staged_write",
			initGit: true,
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				engine := NewPromotionEngine(&promotionWrites{Registry: reg, around: at(string(PromotionStaged), false, crash)}, func(_ context.Context, path string) error {
					return os.MkdirAll(filepath.Join(path, ".git", "objects"), 0o700)
				})
				if _, err := engine.Run(t.Context(), f.projectID); !errors.Is(err, errPromotionCrash) {
					t.Fatalf("run to staged write error = %v want crash", err)
				}
				return stagePathOf(f)
			},
		},
		{
			name: "queued/interrupted_stage_with_reservation",
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionStaged), false)
				testutil.FailErr(t, "move destination to reservation", os.Rename(f.destination, reservationPathOf(f)))
				return stagePathOf(f)
			},
		},
		{
			name: "staged/after_staged_write",
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionStaged), true)
				return stagePathOf(f)
			},
		},
		{
			name: "staged/after_reserve_rename",
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionStaged), true)
				testutil.FailErr(t, "reserve destination", os.Rename(f.destination, reservationPathOf(f)))
				return stagePathOf(f)
			},
		},
		{
			name: "staged/after_install_renames_before_installed_write",
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionInstalled), false)
				return f.destination
			},
		},
		{
			name: "installed/after_installed_write",
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionInstalled), true)
				return f.destination
			},
		},
		{
			name:            "installed/during_cancel_after_uninstall_rename",
			cancelRequested: true,
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionInstalled), true)
				_, err := reg.RequestPromotionCancel(t.Context(), f.projectID)
				testutil.FailErr(t, "record cancel request", err)
				testutil.FailErr(t, "uninstall copy", os.Rename(f.destination, stagePathOf(f)))
				return stagePathOf(f)
			},
		},
		{
			name:            "installed/during_cancel_after_restore_rename",
			cancelRequested: true,
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionInstalled), true)
				_, err := reg.RequestPromotionCancel(t.Context(), f.projectID)
				testutil.FailErr(t, "record cancel request", err)
				testutil.FailErr(t, "uninstall copy", os.Rename(f.destination, stagePathOf(f)))
				testutil.FailErr(t, "restore chosen folder", os.Rename(reservationPathOf(f), f.destination))
				return stagePathOf(f)
			},
		},
		{
			name:      "committed/after_commit_before_cleanup",
			committed: true,
			setup: func(t *testing.T, f *promotionCrashFixture, reg *SQLRegistry) string {
				stopPromotionAt(t, f, reg, string(PromotionCommitted), true)
				return f.destination
			},
		},
	}

	for _, point := range interruptions {
		for _, mut := range []preparedCopyMutation{copyUnchanged, copyFileAdded, copyFileEdited} {
			for _, act := range []promotionMatrixAction{actionCancel, actionRunAgain, actionStartAgain} {
				name := point.name + "/" + mut.String() + "/" + act.String()
				t.Run(name, func(t *testing.T) {
					f, reg := newPromotionCrashFixtureWithGit(t, point.initGit)
					chosenID, err := fspath.EntryIdentity(f.destination)
					testutil.FailErr(t, "identify chosen folder", err)

					copyDir := point.setup(t, f, reg)
					reg = f.reopen(t)

					// Apply user mutation to the prepared copy (or create a user file
					// at StagePath if no copy existed yet on disk).
					var userFileRel, userFileBody string
					mutated := mut != copyUnchanged
					if mutated {
						targetDir := copyDir
						if targetDir == "" {
							targetDir = stagePathOf(f)
							testutil.FailErr(t, "create user dir at stage path", os.MkdirAll(targetDir, 0o700))
						}
						switch mut {
						case copyFileAdded:
							userFileRel, userFileBody = "user-note.txt", "keep me"
							testutil.FailErr(t, "add user file", os.WriteFile(filepath.Join(targetDir, userFileRel), []byte(userFileBody), 0o600))
						case copyFileEdited:
							userFileRel, userFileBody = "idea.txt", "id"
							testutil.FailErr(t, "edit file in copy", os.WriteFile(filepath.Join(targetDir, userFileRel), []byte(userFileBody), 0o600))
						}
					}

					initGitFn := func(_ context.Context, path string) error {
						return os.MkdirAll(filepath.Join(path, ".git", "objects"), 0o700)
					}
					if !point.initGit {
						initGitFn = nil
					}
					engine := NewPromotionEngine(reg, initGitFn)

					assertChosenFolderSafe := func() {
						t.Helper()
						_, destErr := os.Lstat(f.destination)
						if destErr == nil {
							return
						}
						stored, getErr := reg.GetPromotion(t.Context(), f.projectID)
						testutil.FailErr(t, "chosen folder missing must have promotion row", getErr)
						if _, resErr := os.Lstat(stored.ReservationPath); resErr != nil {
							t.Fatalf("chosen folder missing and reservation %q missing: %v", stored.ReservationPath, resErr)
						}
					}

					assertUserFilePreserved := func() {
						t.Helper()
						if !mutated {
							return
						}
						for _, dir := range []string{stagePathOf(f), f.destination} {
							if data, readErr := os.ReadFile(filepath.Join(dir, userFileRel)); readErr == nil && string(data) == userFileBody {
								return
							}
						}
						t.Fatalf("user file %q with body %q was lost", userFileRel, userFileBody)
					}

					if point.committed {
						if act == actionCancel {
							_, err := engine.Cancel(t.Context(), f.projectID)
							assertCancelRefusedCommitted(t, f, reg, err)
						} else {
							p, err := engine.Run(t.Context(), f.projectID)
							testutil.FailErr(t, "finish committed cleanup", err)
							if p.IsDraft || p.Promotion != nil {
								t.Fatalf("committed project after run = %#v", p)
							}
						}
						assertUserFilePreserved()
						assertChosenFolderSafe()
						return
					}

					switch act {
					case actionCancel:
						_, err := engine.Cancel(t.Context(), f.projectID)
						assertChosenFolderSafe()
						assertUserFilePreserved()
						if !mutated {
							testutil.FailErr(t, "cancel unchanged copy", err)
							assertCanceledDraft(t, f, reg)
							restoredID, idErr := fspath.EntryIdentity(f.destination)
							testutil.FailErr(t, "identify restored folder", idErr)
							if restoredID != chosenID {
								t.Fatalf("restored folder identity = %q want %q", restoredID, chosenID)
							}
							return
						}
						if err == nil {
							t.Fatal("cancel deleted a modified prepared copy")
						}
						p, getErr := reg.Get(t.Context(), f.projectID)
						testutil.FailErr(t, "get project after refused cancel", getErr)
						if p.Promotion == nil || !p.Promotion.CancelRequested || p.LeftoverDraft != stagePathOf(f) {
							t.Fatalf("refused cancel state: promotion=%#v leftover=%q want stage=%q", p.Promotion, p.LeftoverDraft, stagePathOf(f))
						}
						// Chosen folder is restored immediately even when copy is preserved.
						restoredID, idErr := fspath.EntryIdentity(f.destination)
						testutil.FailErr(t, "identify restored folder", idErr)
						if restoredID != chosenID {
							t.Fatalf("restored folder identity = %q want %q", restoredID, chosenID)
						}
						// Clearing the named copy lets cancel finish cleanly.
						testutil.FailErr(t, "remove named leftover copy", os.RemoveAll(p.LeftoverDraft))
						_, err = engine.Run(t.Context(), f.projectID)
						testutil.FailErr(t, "finish cancel after clearing copy", err)
						assertCanceledDraft(t, f, reg)

					case actionRunAgain:
						p, err := engine.Run(t.Context(), f.projectID)
						assertChosenFolderSafe()
						assertUserFilePreserved()
						if !mutated {
							testutil.FailErr(t, "run again on unchanged copy", err)
							if point.cancelRequested {
								assertCanceledDraft(t, f, reg)
								return
							}
							if p.IsDraft || p.Promotion != nil {
								t.Fatalf("resumed project = %#v", p)
							}
							if !point.initGit {
								f.requireInstalled(t, p)
							}
							return
						}
						if err == nil {
							t.Fatal("run accepted or deleted a modified prepared copy")
						}
						got, getErr := reg.Get(t.Context(), f.projectID)
						testutil.FailErr(t, "get project after refused run", getErr)
						if got.Promotion == nil || got.Promotion.RecoveryCode != PromotionRecoveryStepFailed {
							t.Fatalf("refused run state: promotion=%#v", got.Promotion)
						}
						// When the modified copy lives at StagePath, LeftoverDraft names it.
						if _, stErr := os.Lstat(stagePathOf(f)); stErr == nil && got.LeftoverDraft != stagePathOf(f) {
							t.Fatalf("leftover draft = %q want %q", got.LeftoverDraft, stagePathOf(f))
						}

					case actionStartAgain:
						// Cancel first (clearing preserved copy if mutated), then start a fresh promotion.
						_, err := engine.Cancel(t.Context(), f.projectID)
						assertChosenFolderSafe()
						assertUserFilePreserved()
						if mutated {
							if err == nil {
								t.Fatal("cancel before start again deleted modified copy")
							}
							p, getErr := reg.Get(t.Context(), f.projectID)
							testutil.FailErr(t, "get project", getErr)
							if p.LeftoverDraft != stagePathOf(f) {
								t.Fatalf("leftover draft = %q want %q", p.LeftoverDraft, stagePathOf(f))
							}
							testutil.FailErr(t, "remove named leftover copy", os.RemoveAll(p.LeftoverDraft))
							_, err = engine.Cancel(t.Context(), f.projectID)
							testutil.FailErr(t, "finish cancel", err)
						} else {
							testutil.FailErr(t, "cancel before start again", err)
						}
						assertCanceledDraft(t, f, reg)
						_, err = engine.Create(t.Context(), f.projectID, f.destination, point.initGit)
						testutil.FailErr(t, "start promotion again", err)
						p, err := engine.Run(t.Context(), f.projectID)
						testutil.FailErr(t, "run fresh promotion", err)
						if p.IsDraft || p.Promotion != nil {
							t.Fatalf("fresh promotion result = %#v", p)
						}
						if !point.initGit {
							f.requireInstalled(t, p)
						}
					}
				})
			}
		}
	}
}

func newPromotionCrashFixtureWithGit(t *testing.T, initGit bool) (*promotionCrashFixture, *SQLRegistry) {
	t.Helper()
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	f := &promotionCrashFixture{dbPath: filepath.Join(t.TempDir(), "store.db"), destination: t.TempDir()}
	f.store = testdbfixture.OpenPath(t, f.dbPath)
	reg := NewSQLRegistry(f.store)
	p, err := reg.Create(ctx, CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	f.projectID, f.source = p.ID, p.Roots[0].Path
	testutil.FailErr(t, "write nested draft folder", os.MkdirAll(filepath.Join(f.source, "notes", "deep"), 0o700))
	for name, body := range map[string]string{"idea.txt": "idea", "notes/a.md": "a", "notes/deep/b.md": "b"} {
		testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(f.source, name), []byte(body), 0o600))
	}
	f.digest, err = workspace.TreeSHA256(ctx, f.source)
	testutil.FailErr(t, "hash draft", err)
	_, err = NewPromotionEngine(reg, nil).Create(ctx, p.ID, f.destination, initGit)
	testutil.FailErr(t, "create promotion", err)
	return f, reg
}

func TestToAPIDerivesWaitingForFromCancelRequestedFirst(t *testing.T) {
	p := &Project{
		ID:      "p-1",
		IsDraft: true,
		Promotion: &Promotion{
			ProjectID:       "p-1",
			DestinationPath: "/tmp/dest",
			Phase:           PromotionStaged,
			CancelRequested: true,
			RecoveryCode:    PromotionRecoveryStepFailed,
			Outcome:         PromotionOutcome{WaitingFor: PromotionWaitChat},
		},
	}
	wireProject := ToAPI(p)
	if wireProject.Promotion == nil {
		t.Fatal("expected wire promotion")
	}
	if wireProject.Promotion.WaitingFor != "" {
		t.Fatalf("waiting_for = %q want empty once cancel is requested", wireProject.Promotion.WaitingFor)
	}
	if wireProject.Promotion.RecoveryCode != string(PromotionRecoveryStepFailed) {
		t.Fatalf("recovery_code = %q want %q", wireProject.Promotion.RecoveryCode, PromotionRecoveryStepFailed)
	}
}
