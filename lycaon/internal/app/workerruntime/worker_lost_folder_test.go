package workerruntime

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testdbseed"
	anchortestsetup "github.com/lycaon/lycaon/internal/testsetup/anchor"
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workermessaging"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func testPromptRenderer(t *testing.T) *prompts.InjectRenderer {
	t.Helper()
	anchortestsetup.Install()
	guidancetestsetup.Install()
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	testutil.FailErr(t, "module root", err)
	return prompts.NewInjectRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root}))
}

func (w *laneWorker) roundFrameAndBoard(t *testing.T) (inject.WorkerRoundFrame, string, string) {
	t.Helper()
	delivery := workermessaging.Delivery{Records: w.records, MissingWork: w.engine.Queue.Branches.MissingWork}
	frame, running, err := delivery.RoundFrame(t.Context(), &api.Session{
		ID: "child", ParentSessionID: "coord", ProjectID: testdbseed.DefaultProjectID,
	})
	testutil.FailErr(t, "read round frame", err)
	if !running {
		t.Fatal("expected running round")
	}
	renderer := testPromptRenderer(t)
	workerBlock := inject.RenderWorkerRoundBlock(t.Context(), renderer, "child", frame)
	roster, err := w.roster().Build(t.Context(), "coord")
	testutil.FailErr(t, "build roster", err)
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	plans, err := surface.CompileToolPlans(1)
	testutil.FailErr(t, "compile tool plans", err)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_investigate",
		Plan:      plans["implement_investigate"],
		Offered:   plans["implement_investigate"].ImmediateNames(),
	})
	testutil.FailErr(t, "new reader", err)
	boardText, err := inject.RenderTurnStateBlock(t.Context(), renderer, "coord", inject.TurnStateInjectInput{
		Reader:  reader,
		Workers: roster.Vars(),
	})
	testutil.FailErr(t, "render turn state", err)
	return frame, workerBlock.Header, boardText
}

// TestLostFolderNoticeFollowsFirstRoundToBeginAndSurvivesRefresh verifies that the lost-folder
// notice hangs on the replacement folder, tells the first round that actually begins in it (even
// when an earlier round prepared that folder and was canceled before beginning, or when the same
// folder was refreshed in between), and does not repeat on the round after.
func TestLostFolderNoticeFollowsFirstRoundToBeginAndSurvivesRefresh(t *testing.T) {
	for _, refreshSameFolder := range []bool{false, true} {
		name := "canceled_after_folder_prepared_before_begin"
		if refreshSameFolder {
			name = "same_folder_refreshed_between_canceled_round_and_next"
		}
		t.Run(name, func(t *testing.T) {
			w := newLaneWorker(t)
			w.loseLane(w.startRound("job-1"))
			w.bindWorkspace(materializedSelector())
			w.useRecords(w.records)

			// Round 2 prepares the replacement folder, then is canceled before beginning.
			w.admitRound("job-2")
			task2, ok := w.engine.Queue.Get("job-2")
			if !ok {
				t.Fatal("job-2 missing")
			}
			lanes := &worker.WorkerLanes{
				Lanes: workerlane.New(w.engine.Workspace, w.records), Records: w.records, State: workerlane.NewM14State(w.engine.Queue),
			}
			roots := []projectroot.RootRef{{ID: fixtureRootID, Label: "primary", Path: w.project, IsPrimary: true}}
			preparedRoot, _, err := lanes.Prepare(t.Context(), task2, roots)
			testutil.FailErr(t, "prepare folder for job-2", err)
			testutil.FailErr(t, "cancel job-2 before begin", w.engine.Queue.Cancel(t.Context(), "job-2", nil))

			if refreshSameFolder {
				latest, ok, err := w.records.LatestPreparation(t.Context(), w.coord, w.workerID)
				testutil.FailErr(t, "latest prep", err)
				if !ok {
					t.Fatal("expected latest preparation")
				}
				_, err = w.records.RecordPreparation(t.Context(), w.coord, workerrecords.Op{ID: "refresh-same-folder"}, w.workerID, workerrecords.Preparation{
					PreparationRef:    preparedRoot,
					BindingGeneration: latest.BindingGeneration + 1,
					StartedFrom:       latest.StartedFrom,
				})
				testutil.FailErr(t, "record refresh on same folder", err)
			}

			// Round 3 is the first round to begin in that folder and must be told.
			r3 := w.startRound("job-3")
			if r3.WorkspaceRoot != preparedRoot {
				t.Fatalf("round 3 root = %q, want %q", r3.WorkspaceRoot, preparedRoot)
			}
			told := w.missingWork()
			if told == nil || !slices.Contains(told.Paths, "app.txt") {
				t.Fatalf("round 3 missingWork = %+v, want app.txt", told)
			}

			// Round 4 begins in the same folder after round 3 and is not told again.
			w.settleWithoutResult("job-3", "complete")
			w.startRound("job-4")
			if told := w.missingWork(); told != nil {
				t.Fatalf("round 4 missingWork = %+v, want nil", told)
			}
		})
	}
}

// TestLostFolderCopyMatchesFolderContentsBeforeAndAfterCheckpoint checks that both the worker
// prompt and coordinator board truthfully report whether the replacement folder started again from
// the project or was set back to a saved checkpoint, matching what is actually in the folder.
func TestLostFolderCopyMatchesFolderContentsBeforeAndAfterCheckpoint(t *testing.T) {
	t.Run("lost_before_first_checkpoint", func(t *testing.T) {
		w := newLaneWorker(t)
		w.loseLane(w.startRound("job-1"))
		w.bindWorkspace(materializedSelector())
		w.useRecords(w.records)

		r2 := w.startRound("job-2")
		if got := w.readBranch(r2.WorkspaceRoot, "app.txt"); got != "trunk\n" {
			t.Fatalf("folder contents = %q, want project source %q", got, "trunk\n")
		}
		frame, workerText, boardText := w.roundFrameAndBoard(t)
		if frame.Workspace != workerrecords.WorkspaceProject {
			t.Fatalf("frame.Workspace = %q, want %q", frame.Workspace, workerrecords.WorkspaceProject)
		}
		if frame.MissingWork == nil || frame.MissingWork.StartedFrom != workerrecords.StartedFromProject || len(frame.MissingWork.Folders) != 1 {
			t.Fatalf("frame.MissingWork = %+v, want started_from=project and 1 kept folder", frame.MissingWork)
		}
		if !strings.Contains(workerText, "started again from the project's current source") || strings.Contains(workerText, "still holds your earlier work") || strings.Contains(workerText, "last saved state") {
			t.Fatalf("worker prompt untruthful: %q", workerText)
		}
		if !strings.Contains(workerText, frame.MissingWork.Folders[0]) {
			t.Fatalf("worker prompt missing kept folder %q: %q", frame.MissingWork.Folders[0], workerText)
		}
		if !strings.Contains(boardText, "started again from the project's current source") || strings.Contains(boardText, "last saved state") {
			t.Fatalf("coordinator board untruthful: %q", boardText)
		}
		if !strings.Contains(boardText, frame.MissingWork.Folders[0]) {
			t.Fatalf("coordinator board missing kept folder %q: %q", frame.MissingWork.Folders[0], boardText)
		}
	})

	t.Run("lost_after_checkpoint", func(t *testing.T) {
		w := newLaneWorker(t)
		w.sealedResult("job-1", "cp-saved", "saved-v1\n")
		// Start round 2 in the same lane, make an unsaved edit, then lose the folder without a
		// rebuildable journal checkpoint so round 3 gets a fresh folder restored from cp-saved.
		r2 := w.startRound("job-2")
		laneID := filepath.Base(r2.WorkspaceRoot)
		w.recordConnection(r2.WorkspaceRoot)
		mutate(t, w.liveView(r2.WorkspaceRoot), "unsaved-v2\n")
		// Clear the journal's rebuild checkpoint so recovery cannot rebuild the old folder in place
		// and instead quarantines the unsaved edit and marks the folder lost.
		j, err := w.engine.Recovery.LoadWorkerJournal(laneID)
		testutil.FailErr(t, "load journal", err)
		j.LastPublishedCheckpointID = ""
		j.ParentCheckpointIDs = nil
		testutil.FailErr(t, "save journal without rebuild checkpoint", w.engine.Recovery.SaveWorkerJournal(j))

		engine := w.boot()
		w.useRecords(w.records)
		testutil.FailErr(t, "startup recovery", engine.RecoverWorkerViews(t.Context()))
		w.settleWithoutResult("job-2", "failed")
		w.bindWorkspace(materializedSelector())
		w.useRecords(w.records)

		r3 := w.startRound("job-3")
		if got := w.readBranch(r3.WorkspaceRoot, "app.txt"); got != "cp-saved\n" {
			t.Fatalf("folder contents = %q, want saved checkpoint %q", got, "cp-saved\n")
		}
		frame, workerText, boardText := w.roundFrameAndBoard(t)
		if frame.Workspace != workerrecords.WorkspaceRestored {
			t.Fatalf("frame.Workspace = %q, want %q", frame.Workspace, workerrecords.WorkspaceRestored)
		}
		if frame.MissingWork == nil || frame.MissingWork.StartedFrom != "saved" || len(frame.MissingWork.Folders) != 1 {
			t.Fatalf("frame.MissingWork = %+v, want started_from=saved and 1 kept folder", frame.MissingWork)
		}
		if !strings.Contains(workerText, "set back to its last saved state") || strings.Contains(workerText, "still holds your earlier work") || strings.Contains(workerText, "project's current source") {
			t.Fatalf("worker prompt untruthful: %q", workerText)
		}
		if !strings.Contains(workerText, frame.MissingWork.Folders[0]) {
			t.Fatalf("worker prompt missing kept folder %q: %q", frame.MissingWork.Folders[0], workerText)
		}
		if !strings.Contains(boardText, "set its workspace back to the last saved state") || strings.Contains(boardText, "project's current source") {
			t.Fatalf("coordinator board untruthful: %q", boardText)
		}
		if !strings.Contains(boardText, frame.MissingWork.Folders[0]) {
			t.Fatalf("coordinator board missing kept folder %q: %q", frame.MissingWork.Folders[0], boardText)
		}
	})
}

// TestMissingWorkReadsLostFolderEvenWhenLostJobRowIsDamaged verifies that when the lost round's
// job row is damaged, MissingWork still reads its whole interrupted records from the recorded
// lost folder and continues walking to an older loss before it.
func TestMissingWorkReadsLostFolderEvenWhenLostJobRowIsDamaged(t *testing.T) {
	w := newLaneWorker(t)
	w.loseLane(w.startRound("job-1"))
	w.bindWorkspace(mountedSelector())
	w.useRecords(w.records)
	w.loseLane(w.startRound("job-2"))

	// Damage job-2's worker_jobs row while its interrupted records remain intact.
	_, err := w.database.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_status = 'unheard-of' WHERE id = 'job-2'`)
	testutil.FailErr(t, "damage job-2 row", err)

	w.bindWorkspace(materializedSelector())
	w.useRecords(w.records)
	w.startRound("job-3")

	told := w.missingWork()
	if told == nil || told.Unread || !slices.Contains(told.Paths, "app.txt") || len(told.Folders) != 2 {
		t.Fatalf("missingWork with damaged lost job = %+v, want Unread=false, app.txt, and 2 folders", told)
	}
}

// TestDamagedJournalRecoveryAndTransientErrors verifies:
//   - Tree provably absent + journal undecodable -> treated as lost (not locked out); RefreshIdle
//     does not error; next round gets a new folder from last checkpoint or project, keeps the
//     damaged folder + journal on disk, and reports Unread=true.
//   - Volume missing (branches root missing) -> RefreshIdle and ClaimWorkerBranch error, then work
//     once the volume returns.
//   - Journal unreadable (permission denied) -> RefreshIdle and ClaimWorkerBranch error, then work
//     once permissions are restored.
func TestDamagedJournalRecoveryAndTransientErrors(t *testing.T) {
	for _, withCheckpoint := range []bool{false, true} {
		name := "without_earlier_checkpoint"
		if withCheckpoint {
			name = "with_earlier_checkpoint"
		}
		t.Run(name, func(t *testing.T) {
			t.Run("corrupt_journal_absent_tree", func(t *testing.T) {
				w := newLaneWorker(t)
				var firstRoot string
				if withCheckpoint {
					w.sealedResult("job-1", "cp-1", "saved-v1\n")
					prep, ok, err := w.records.LatestPreparation(t.Context(), w.coord, w.workerID)
					testutil.FailErr(t, "latest prep", err)
					if !ok {
						t.Fatal("expected latest prep")
					}
					firstRoot = prep.PreparationRef
				} else {
					r1 := w.startRound("job-1")
					firstRoot = r1.WorkspaceRoot
					w.settleWithoutResult("job-1", "failed")
				}
				laneID := filepath.Base(firstRoot)
				journalPath := filepath.Join(w.engine.Recovery.RootDir(), "journals", laneID+".json")
				testutil.FailErr(t, "settle live view", w.engine.Workspace.SettleBranchRuntime(t.Context(), laneID, firstRoot))
				testutil.FailErr(t, "corrupt journal", os.WriteFile(journalPath, []byte("{corrupt"), 0o600))
				testutil.FailErr(t, "remove branch tree", os.RemoveAll(firstRoot))

				// RefreshIdle sees the lost folder and does not error.
				task1, ok := w.engine.Queue.Get("job-1")
				if !ok {
					t.Fatal("job-1 missing")
				}
				lanes := &worker.WorkerLanes{
					Lanes: workerlane.New(w.engine.Workspace, w.records), Records: w.records, State: workerlane.NewM14State(w.engine.Queue),
				}
				roots := []projectroot.RootRef{{ID: fixtureRootID, Label: "primary", Path: w.project, IsPrimary: true}}
				if refreshed, err := lanes.Refresh(t.Context(), task1, roots); err != nil || refreshed {
					t.Fatalf("RefreshIdle with corrupt journal + absent tree = (%v, %v), want (false, nil)", refreshed, err)
				}

				w.bindWorkspace(materializedSelector())
				w.useRecords(w.records)
				r2 := w.startRound("job-2")
				if r2.WorkspaceRoot == firstRoot {
					t.Fatalf("expected new folder, still got %q", r2.WorkspaceRoot)
				}
				// Damaged folder metadata and its journal remain on disk.
				if _, err := os.Stat(enginepaths.MetaDirForBranchRoot(firstRoot)); err != nil {
					t.Fatalf("damaged folder metadata removed: %v", err)
				}
				if _, err := os.Stat(journalPath); err != nil {
					t.Fatalf("damaged journal removed: %v", err)
				}
				wantContent := "trunk\n"
				wantStartedFrom := workerrecords.StartedFromProject
				if withCheckpoint {
					wantContent = "cp-1\n"
					wantStartedFrom = "saved"
				}
				if got := w.readBranch(r2.WorkspaceRoot, "app.txt"); got != wantContent {
					t.Fatalf("round 2 folder contents = %q, want %q", got, wantContent)
				}
				told := w.missingWork()
				if told == nil || !told.Unread || told.StartedFrom != wantStartedFrom {
					t.Fatalf("round 2 missingWork = %+v, want Unread=true StartedFrom=%q", told, wantStartedFrom)
				}
			})

			t.Run("volume_missing_then_returns", func(t *testing.T) {
				w := newLaneWorker(t)
				var firstRoot string
				if withCheckpoint {
					w.sealedResult("job-1", "cp-1", "saved-v1\n")
					prep, _, err := w.records.LatestPreparation(t.Context(), w.coord, w.workerID)
					testutil.FailErr(t, "latest prep", err)
					firstRoot = prep.PreparationRef
				} else {
					r1 := w.startRound("job-1")
					firstRoot = r1.WorkspaceRoot
					w.settleWithoutResult("job-1", "failed")
				}
				testutil.FailErr(t, "settle live view", w.engine.Workspace.SettleBranchRuntime(t.Context(), filepath.Base(firstRoot), firstRoot))
				testutil.FailErr(t, "remove branch tree", os.RemoveAll(firstRoot))

				branchRoot := w.engine.Workspace.BranchBase()
				hiddenRoot := branchRoot + ".offline"
				testutil.FailErr(t, "hide volume", os.Rename(branchRoot, hiddenRoot))
				t.Cleanup(func() { _ = os.Rename(hiddenRoot, branchRoot) })

				task1, _ := w.engine.Queue.Get("job-1")
				lanes := &worker.WorkerLanes{
					Lanes: workerlane.New(w.engine.Workspace, w.records), Records: w.records, State: workerlane.NewM14State(w.engine.Queue),
				}
				roots := []projectroot.RootRef{{ID: fixtureRootID, Label: "primary", Path: w.project, IsPrimary: true}}
				if _, err := lanes.Refresh(t.Context(), task1, roots); err == nil {
					t.Fatal("RefreshIdle succeeded while branches volume was missing")
				}
				w.admitRound("job-2")
				if _, err := w.engine.Queue.Branches.ClaimWorkerBranch(t.Context(), "job-2"); err == nil {
					t.Fatal("ClaimWorkerBranch succeeded while branches volume was missing")
				}

				// Volume returns -> next try works.
				testutil.FailErr(t, "restore volume", os.Rename(hiddenRoot, branchRoot))
				if _, err := lanes.Refresh(t.Context(), task1, roots); err != nil {
					t.Fatalf("RefreshIdle after volume returned: %v", err)
				}
				_, err := w.engine.Queue.Branches.ClaimWorkerBranch(t.Context(), "job-2")
				testutil.FailErr(t, "ClaimWorkerBranch after volume returned", err)
			})

			t.Run("journal_permission_error_then_restored", func(t *testing.T) {
				if os.Geteuid() == 0 {
					t.Skip("root ignores file permissions")
				}
				w := newLaneWorker(t)
				var firstRoot string
				if withCheckpoint {
					w.sealedResult("job-1", "cp-1", "saved-v1\n")
					prep, _, err := w.records.LatestPreparation(t.Context(), w.coord, w.workerID)
					testutil.FailErr(t, "latest prep", err)
					firstRoot = prep.PreparationRef
				} else {
					r1 := w.startRound("job-1")
					firstRoot = r1.WorkspaceRoot
					w.settleWithoutResult("job-1", "failed")
				}
				laneID := filepath.Base(firstRoot)
				testutil.FailErr(t, "settle live view", w.engine.Workspace.SettleBranchRuntime(t.Context(), laneID, firstRoot))
				testutil.FailErr(t, "remove branch tree", os.RemoveAll(firstRoot))

				journalPath := filepath.Join(w.engine.Recovery.RootDir(), "journals", laneID+".json")
				testutil.FailErr(t, "chmod journal 0000", os.Chmod(journalPath, 0o000))
				t.Cleanup(func() { _ = os.Chmod(journalPath, 0o600) })

				task1, _ := w.engine.Queue.Get("job-1")
				lanes := &worker.WorkerLanes{
					Lanes: workerlane.New(w.engine.Workspace, w.records), Records: w.records, State: workerlane.NewM14State(w.engine.Queue),
				}
				roots := []projectroot.RootRef{{ID: fixtureRootID, Label: "primary", Path: w.project, IsPrimary: true}}
				if _, err := lanes.Refresh(t.Context(), task1, roots); err == nil {
					t.Fatal("RefreshIdle succeeded while journal was unreadable")
				}
				w.admitRound("job-2")
				if _, err := w.engine.Queue.Branches.ClaimWorkerBranch(t.Context(), "job-2"); err == nil {
					t.Fatal("ClaimWorkerBranch succeeded while journal was unreadable")
				}

				// Restore permissions -> next try works.
				testutil.FailErr(t, "restore journal 0600", os.Chmod(journalPath, 0o600))
				if _, err := lanes.Refresh(t.Context(), task1, roots); err != nil {
					t.Fatalf("RefreshIdle after journal permissions restored: %v", err)
				}
				_, err := w.engine.Queue.Branches.ClaimWorkerBranch(t.Context(), "job-2")
				testutil.FailErr(t, "ClaimWorkerBranch after journal permissions restored", err)
			})
		})
	}
}
