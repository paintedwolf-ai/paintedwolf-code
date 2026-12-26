package workerruntime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workermessaging"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/pkg/api"
)

func (w *laneWorker) roster() workerroster.Source {
	queue := w.engine.Queue
	return workerroster.Source{
		Reader: workerops.NewReader(w.records, queue, nil, nil), Shown: workerroster.NewShownQuestions(), MissingWork: queue.Branches.MissingWork,
	}
}

// The outcome of a stopped worker reaches its coordinator whatever its job cannot say, names that,
// and then no longer waits.
func TestTheOutcomeOfAStoppedDamagedWorkerIsDelivered(t *testing.T) {
	guidancetestsetup.Install()
	for column, c := range map[string]struct{ value, fact string }{
		"scope_json":        {`{"mode":7}`, "scope"},
		"files_json":        {`{"mode":7}`, "files"},
		"result_json":       {`{"status":7}`, "result"},
		"failure_json":      {`{"code":7}`, "failure"},
		"workspace_relpath": {"/elsewhere", "workspace"},
		"merge_status":      {"unheard-of", "landing"},
		"created_at":        {"yesterday", "times"},
		"started_at":        {"yesterday", "times"},
		"prerequisite":      {"", "prerequisites"},
	} {
		t.Run(column, func(t *testing.T) {
			w := newLaneWorker(t)
			round := w.startRound("job-1")
			mutate(t, w.liveView(round.WorkspaceRoot), "edit\n")
			queue := w.engine.Queue
			if column == "prerequisite" {
				_, err := queue.Enqueue(t.Context(), api.WorkerTask{
					ID: "job-0", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: w.project, WorkspaceRootID: fixtureRootID,
					AgentType: "implementer", Prompt: "before", Brief: "before", ExecutionTarget: api.ExecutionTargetLocal,
				})
				testutil.FailErr(t, "enqueue the prerequisite", err)
				_, err = w.database.ExecContext(t.Context(), `INSERT INTO worker_prerequisites (worker_job_id, prerequisite_id) VALUES ('job-1', 'job-0')`)
				testutil.FailErr(t, "add the prerequisite", err)
				_, err = w.database.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', merge_status = 'unheard-of' WHERE id = 'job-0'`)
				testutil.FailErr(t, "damage the prerequisite", err)
			} else {
				_, err := w.database.ExecContext(t.Context(), `UPDATE worker_jobs SET `+column+` = ? WHERE id = 'job-1'`, c.value)
				testutil.FailErr(t, "damage the job", err)
			}
			testutil.FailErr(t, "stop", queue.Cancel(t.Context(), "job-1", nil))

			parent := newParentTranscript(queue)
			maintain(t, queue, parent)

			var stored api.WorkerResult
			var raw string
			testutil.FailErr(t, "read the result", w.database.QueryRowContext(t.Context(), `SELECT result_json FROM worker_jobs WHERE id = 'job-1'`).Scan(&raw))
			testutil.FailErr(t, "decode the result", json.Unmarshal([]byte(raw), &stored))
			if !slices.Equal(stored.UnreadFacts, []string{c.fact}) {
				t.Fatalf("the stop recorded unread facts %v, want %s", stored.UnreadFacts, c.fact)
			}
			if parent.card == nil || parent.card.Status != api.WorkerSummaryStatusCanceled || !strings.Contains(parent.card.Envelope, c.fact) {
				t.Fatalf("the coordinator was told %+v", parent.card)
			}
			reader := workerops.NewReader(w.records, queue, nil, nil)
			reading, err := workeroutcomes.ReadParent(t.Context(), workeroutcomes.ReadParentRequest{
				ProjectID: testdbseed.DefaultProjectID, CoordinatorSessionID: "coord", WorkerEnabled: true, Ledger: queue,
				Facts: workeroutcomes.WorkerFactsPort{Records: w.records, Readiness: workeroutcomes.WorkerReadiness(reader.Readiness)},
			})
			testutil.FailErr(t, "read the parent", err)
			if !reading.Known || len(reading.PendingDeliveryJobs) != 0 || len(reading.Workers) != 1 || reading.Workers[0].ScopeMode != api.TaskScopeModeWrite {
				t.Fatalf("the parent reads %+v", reading)
			}
			_, err = w.roster().Board(t.Context(), "coord")
			testutil.FailErr(t, "show the coordinator its workers", err)
		})
	}
}

// A round that an interruption cut into says so to its worker, its coordinator and the person, and
// says when that cannot be read. The worker's next round does not repeat it.
func TestAnInterruptedRoundSaysWhatMayBeMissing(t *testing.T) {
	w := newLaneWorker(t)
	round := w.startRound("job-1")
	lane := *round
	lane.ID = filepath.Base(round.WorkspaceRoot)
	w.recordConnection(round.WorkspaceRoot)
	view := w.liveView(round.WorkspaceRoot)
	mutate(t, view, "checkpoint-A\n")
	w.publish(&lane, view, "cp-A")
	if told := w.missingWork(); told != nil {
		t.Fatalf("before any interruption: %+v", told)
	}
	mutate(t, view, "unsaved\n")

	engine := w.boot()
	w.useRecords(w.records)
	testutil.FailErr(t, "startup recovery", engine.RecoverWorkerViews(t.Context()))
	claimed, err := engine.Queue.Branches.ClaimWorkerBranch(t.Context(), round.ID)
	testutil.FailErr(t, "claim again", err)
	if got := w.readBranch(claimed.WorkspaceRoot, "app.txt"); got != "checkpoint-A\n" {
		t.Fatalf("resumed branch shows %q", got)
	}
	told := w.missingWork()
	if told == nil || !slices.Equal(told.Paths, []string{"app.txt"}) || told.Unread || len(told.Folders) != 1 || !quarantineHolds(t, told.Folders[0], "unsaved\n") {
		t.Fatalf("after the interruption: %+v", told)
	}

	records, err := engine.Recovery.ListInterruptedRecords(lane.ID)
	testutil.FailErr(t, "interrupted records", err)
	record := records[0].QuarantineDir + ".json"
	raw, err := os.ReadFile(record)
	testutil.FailErr(t, "read the record", err)
	testutil.FailErr(t, "damage the record", os.WriteFile(record, []byte("{"), 0o600))
	if told := w.missingWork(); told == nil || !told.Unread {
		t.Fatalf("with an unreadable record: %+v", told)
	}
	// A subsequent startup recovery with nothing interrupted since still restores
	// the worker's workspace and tells it that its earlier record could not be read.
	engine = w.boot()
	w.useRecords(w.records)
	testutil.FailErr(t, "startup recovery with damaged earlier record", engine.RecoverWorkerViews(t.Context()))
	claimed, err = engine.Queue.Branches.ClaimWorkerBranch(t.Context(), round.ID)
	testutil.FailErr(t, "claim again with damaged earlier record", err)
	if told := w.missingWork(); told == nil || !told.Unread {
		t.Fatalf("after recovery with damaged earlier record: %+v", told)
	}
	// Keep round 1's record damaged and start round 2 in the same workspace:
	// round 2 and the board say nothing, while round 1 still reports unread.
	_, err = engine.Queue.Complete(t.Context(), claimed, api.WorkerResult{Status: "complete", Summary: "done"})
	testutil.FailErr(t, "finish the round", err)
	w.startRound("job-2")
	if told := w.missingWork(); told != nil {
		t.Fatalf("in round 2 with round 1 damaged: %+v, want nil", told)
	}
	r1Missing, err := engine.Queue.Branches.MissingWork(t.Context(), "job-1")
	testutil.FailErr(t, "round 1 MissingWork", err)
	if r1Missing == nil || !r1Missing.Unread {
		t.Fatalf("round 1 MissingWork = %+v, want Unread=true", r1Missing)
	}
	testutil.FailErr(t, "restore the record", os.WriteFile(record, raw, 0o600))
}

func TestStoppedRoundOwnsSetAsideWorkAndJournalWriteFailureBlocksClaim(t *testing.T) {
	t.Run("stopped_round_owns_set_aside_work_after_next_round_begins", func(t *testing.T) {
		w := newLaneWorker(t)
		w.bindWorkspace(materializedSelector())
		w.useRecords(w.records)
		r1 := w.startRound("job-1")
		writeTreeFile(t, r1.WorkspaceRoot, "app.txt", "stopped-edit\n")
		testutil.FailErr(t, "stop round 1", w.engine.Queue.Cancel(t.Context(), "job-1", nil))

		r1Before, err := w.engine.Queue.Branches.MissingWork(t.Context(), "job-1")
		testutil.FailErr(t, "round 1 MissingWork before r2", err)
		if r1Before == nil || !slices.Contains(r1Before.Paths, "app.txt") {
			t.Fatalf("round 1 MissingWork before r2 = %+v, want app.txt", r1Before)
		}

		// Begin round 2 in the same workspace: round 2 reports nothing, round 1 keeps its set-aside work.
		w.startRound("job-2")
		if told := w.missingWork(); told != nil {
			t.Fatalf("round 2 missingWork = %+v, want nil", told)
		}
		r1After, err := w.engine.Queue.Branches.MissingWork(t.Context(), "job-1")
		testutil.FailErr(t, "round 1 MissingWork after r2", err)
		if r1After == nil || !slices.Contains(r1After.Paths, "app.txt") {
			t.Fatalf("round 1 MissingWork after r2 = %+v, want app.txt", r1After)
		}
	})

	t.Run("journal_write_failure_stops_round_and_keeps_prior_round", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory permissions")
		}
		w := newLaneWorker(t)
		r1 := w.startRound("job-1")
		laneID := filepath.Base(r1.WorkspaceRoot)
		j1, err := w.engine.Recovery.LoadWorkerJournal(laneID)
		testutil.FailErr(t, "load journal after r1", err)
		if j1.ActiveRoundID != recovery.RoundID("job-1") {
			t.Fatalf("ActiveRoundID after r1 = %q, want job-1", j1.ActiveRoundID)
		}
		_, err = w.engine.Queue.Complete(t.Context(), r1, api.WorkerResult{Status: "complete", Summary: "done"})
		testutil.FailErr(t, "complete r1", err)

		// Enqueue and admit round 2, then block writes to the recovery journals directory.
		w.admitRound("job-2")
		journalsDir := filepath.Join(w.engine.Recovery.RootDir(), "journals")
		testutil.FailErr(t, "chmod journals 0555", os.Chmod(journalsDir, 0o555))
		t.Cleanup(func() { _ = os.Chmod(journalsDir, 0o755) })

		if _, err := w.engine.Queue.Branches.ClaimWorkerBranch(t.Context(), "job-2"); err == nil {
			t.Fatal("expected ClaimWorkerBranch to fail when journal write is refused")
		}
		jStill, err := w.engine.Recovery.LoadWorkerJournal(laneID)
		testutil.FailErr(t, "load journal after failed r2 claim", err)
		if jStill.ActiveRoundID != recovery.RoundID("job-1") {
			t.Fatalf("ActiveRoundID after failed r2 claim = %q, want prior round job-1", jStill.ActiveRoundID)
		}

		// Restoring permissions lets round 2 claim and advance ActiveRoundID.
		testutil.FailErr(t, "restore journals 0755", os.Chmod(journalsDir, 0o755))
		_, err = w.engine.Queue.Branches.ClaimWorkerBranch(t.Context(), "job-2")
		testutil.FailErr(t, "retry r2 claim", err)
		j2, err := w.engine.Recovery.LoadWorkerJournal(laneID)
		testutil.FailErr(t, "load journal after r2 claim", err)
		if j2.ActiveRoundID != recovery.RoundID("job-2") {
			t.Fatalf("ActiveRoundID after r2 claim = %q, want job-2", j2.ActiveRoundID)
		}
	})
}

// A round whose workspace could not be rebuilt ends. The next one, in a new workspace, is told what
// was in the lost one, and the round after it is not.
func TestTheRoundAfterALostWorkspaceIsToldWhatItHeld(t *testing.T) {
	w := newLaneWorker(t)
	w.loseLane(w.startRound("job-1"))
	w.bindWorkspace(materializedSelector())
	w.useRecords(w.records)
	next := w.startRound("job-2")
	told := w.missingWork()
	if told == nil || !slices.Contains(told.Paths, "app.txt") || len(told.Folders) != 1 || !quarantineHolds(t, told.Folders[0], "only-copy\n") {
		t.Fatalf("after the lost workspace: %+v", told)
	}
	writeTreeFile(t, next.WorkspaceRoot, "app.txt", "second try\n")
	w.settleWithoutResult("job-2", "complete")
	w.startRound("job-3")
	if told := w.missingWork(); told != nil {
		t.Fatalf("in the round after it: %+v", told)
	}
}

func TestLostLaneRoundSurvivesCanceledRoundsLandingChainedLossesAndReboot(t *testing.T) {
	t.Run("one_canceled_round_between_loss_and_replacement", func(t *testing.T) {
		w := newLaneWorker(t)
		w.loseLane(w.startRound("job-1"))
		// Round 2 is admitted and canceled while waiting (never claims a lane).
		w.admitRound("job-2")
		testutil.FailErr(t, "cancel waiting round 2", w.engine.Queue.Cancel(t.Context(), "job-2", nil))
		w.bindWorkspace(materializedSelector())
		w.useRecords(w.records)
		w.startRound("job-3")
		told := w.missingWork()
		if told == nil || !slices.Contains(told.Paths, "app.txt") {
			t.Fatalf("round 3 after 1 canceled round: %+v, want app.txt", told)
		}
	})

	t.Run("two_canceled_rounds_between_loss_and_replacement", func(t *testing.T) {
		w := newLaneWorker(t)
		w.loseLane(w.startRound("job-1"))
		for _, id := range []string{"job-2", "job-3"} {
			w.admitRound(id)
			testutil.FailErr(t, "cancel waiting "+id, w.engine.Queue.Cancel(t.Context(), id, nil))
		}
		w.bindWorkspace(materializedSelector())
		w.useRecords(w.records)
		w.startRound("job-4")
		told := w.missingWork()
		if told == nil || !slices.Contains(told.Paths, "app.txt") {
			t.Fatalf("round 4 after 2 canceled rounds: %+v, want app.txt", told)
		}
	})

	t.Run("replacement_after_landing_tells_nothing", func(t *testing.T) {
		w := newLaneWorker(t)
		r1 := w.startRound("job-1")
		lane := *r1
		lane.ID = filepath.Base(r1.WorkspaceRoot)
		w.recordConnection(r1.WorkspaceRoot)
		view := w.liveView(r1.WorkspaceRoot)
		mutate(t, view, "landed-change\n")
		w.publish(&lane, view, "cp-landed")
		_, err := w.engine.Queue.Complete(t.Context(), r1, api.WorkerResult{Status: "complete", Summary: "done"})
		testutil.FailErr(t, "complete r1", err)
		// Mark round 1 landed so round 2 replaces the lane via ActionRefresh (not a lost lane).
		round1, ok, err := w.records.RoundByJob(t.Context(), "job-1")
		testutil.FailErr(t, "round 1", err)
		if !ok || round1.ResultID == "" {
			t.Fatalf("round 1 = %+v (ok=%v)", round1, ok)
		}
		_, err = w.records.SetChange(t.Context(), w.coord, workerrecords.Op{ID: "land-1"}, round1.ResultID, workerrecords.Change{State: workerrecords.ChangeLanded})
		testutil.FailErr(t, "land round 1", err)
		w.startRound("job-2")
		if told := w.missingWork(); told != nil {
			t.Fatalf("after landing replacement: %+v, want nil", told)
		}
	})

	t.Run("two_losses_in_a_row", func(t *testing.T) {
		w := newLaneWorker(t)
		w.loseLane(w.startRound("job-1"))
		w.bindWorkspace(mountedSelector())
		w.useRecords(w.records)
		w.loseLane(w.startRound("job-2"))
		w.bindWorkspace(materializedSelector())
		w.useRecords(w.records)
		w.startRound("job-3")
		told := w.missingWork()
		if told == nil || !slices.Contains(told.Paths, "app.txt") || len(told.Folders) != 2 {
			t.Fatalf("after two consecutive losses: %+v, want app.txt and 2 folders", told)
		}
	})

	t.Run("app_stop_between_loss_and_replacement", func(t *testing.T) {
		w := newLaneWorker(t)
		w.loseLane(w.startRound("job-1"))
		// Reboot app between loss and replacement.
		w.selector = materializedSelector()
		w.boot()
		w.useRecords(w.records)
		w.startRound("job-2")
		told := w.missingWork()
		if told == nil || !slices.Contains(told.Paths, "app.txt") {
			t.Fatalf("after reboot between loss and replacement: %+v, want app.txt", told)
		}
	})
}

// missingWork is what the running round's worker and its coordinator are told, which is the same.
func (w *laneWorker) missingWork() *api.WorkerMissingWork {
	w.t.Helper()
	delivery := workermessaging.Delivery{Records: w.records, MissingWork: w.engine.Queue.Branches.MissingWork}
	frame, running, err := delivery.RoundFrame(w.t.Context(), &api.Session{ID: "child", ParentSessionID: "coord", ProjectID: testdbseed.DefaultProjectID})
	testutil.FailErr(w.t, "read the round", err)
	board, err := w.roster().Board(w.t.Context(), "coord")
	testutil.FailErr(w.t, "read the board", err)
	if !running || len(board) != 1 || !reflect.DeepEqual(board[0].MissingWork, frame.MissingWork) {
		w.t.Fatalf("running=%v: the worker is told %+v, the board shows %+v", running, frame.MissingWork, board)
	}
	return frame.MissingWork
}
