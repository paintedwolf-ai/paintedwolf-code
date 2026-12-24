package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func (f *settlementFixture) startReadRound(t *testing.T) {
	t.Helper()
	_ = f.seedAndClaim(t, api.WorkerTask{
		ID:    "job-1",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}, nil)
}

func (f *settlementFixture) instruct(t *testing.T, opID, body string) int64 {
	t.Helper()
	rec, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: opID}, f.worker.WorkerID, workerrecords.MessageSpec{Body: body})
	testutil.FailErr(t, "append "+opID, err)
	return rec.Seq
}

func (f *settlementFixture) requestStop(t *testing.T) {
	t.Helper()
	_, err := f.records.RequestStop(t.Context(), f.coord, f.worker.WorkerID)
	testutil.FailErr(t, "request stop", err)
}

func (f *settlementFixture) fence(t *testing.T) {
	t.Helper()
	_, err := f.q.RequestCancellation(t.Context(), "job-1")
	testutil.FailErr(t, "request cancellation", err)
}

func (f *settlementFixture) settleStopped(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "finish canceled", f.q.FinishCanceled(t.Context(), "job-1", &api.WorkerResult{
		Status:     string(api.WorkerStatusCanceled),
		Provenance: api.WorkerResultProvenanceStopped,
	}))
}

// assertStopRecordedAt reports whether a stop is in force and which message
// sequence it was given at.
func (f *settlementFixture) assertStopRecordedAt(t *testing.T, wantSeq int64) {
	t.Helper()
	w, err := db.New(f.db).GetWorker(t.Context(), f.worker.WorkerID)
	testutil.FailErr(t, "worker", err)
	if !w.StopRequestedAt.Valid || !w.StopRequestedSeq.Valid || w.StopRequestedSeq.Int64 != wantSeq {
		t.Fatalf("stop = (at=%v seq=%v), want one recorded at seq %d", w.StopRequestedAt, w.StopRequestedSeq, wantSeq)
	}
}

func (f *settlementFixture) assertOutstanding(t *testing.T, want ...int64) {
	t.Helper()
	out, err := f.records.Messages.ListOutstanding(t.Context(), f.child, f.worker.WorkerID, workerrecords.OutstandingOptions{
		Limit: workerrecords.MaxPageMessages, MaxBytes: workerrecords.MaxHistoryPageBytes,
	})
	testutil.FailErr(t, "outstanding", err)
	got := make([]int64, 0, len(out.Messages))
	for _, m := range out.Messages {
		got = append(got, m.Seq)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("outstanding = %v, want %v", got, want)
	}
}

// assertInstructionRound checks that the stopped round was followed by exactly
// one round, opened by the given instructions, and that the stop is cleared.
func (f *settlementFixture) assertInstructionRound(t *testing.T, wantOpening ...int64) {
	t.Helper()
	rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
	testutil.FailErr(t, "rounds", err)
	wantJob := NextRoundJobID("job-1")
	if len(rounds) != 2 || rounds[0].NextRound != 2 || rounds[0].NextRefused != "" ||
		rounds[1].JobID != wantJob || rounds[1].StartedBy != api.WorkerRoundStartedByInstruction {
		t.Fatalf("rounds = %+v, want round 1 next=2 and round 2 job=%s started_by=instruction", rounds, wantJob)
	}
	w, err := db.New(f.db).GetWorker(t.Context(), f.worker.WorkerID)
	testutil.FailErr(t, "worker", err)
	if w.StopRequestedAt.Valid || w.StopRequestedSeq.Valid {
		t.Fatalf("stop not cleared by round 2: at=%v seq=%v", w.StopRequestedAt, w.StopRequestedSeq)
	}
	frame, ok, err := f.records.RoundFrame(t.Context(), f.child)
	testutil.FailErr(t, "round 2 frame", err)
	got := make([]int64, 0, len(frame.Instructions))
	for _, m := range frame.Instructions {
		got = append(got, m.Seq)
	}
	if !ok || frame.Ordinal != 2 || !slices.Equal(got, wantOpening) {
		t.Fatalf("round %d opening = %v (ok=%v), want round 2 %v", frame.Ordinal, got, ok, wantOpening)
	}
	startedBy, admitted, err := f.records.SettlementRoundStartedBy(t.Context(), wantJob)
	testutil.FailErr(t, "settlement started by", err)
	if !admitted || startedBy != api.WorkerRoundStartedByInstruction {
		t.Fatalf("SettlementRoundStartedBy = (%q, %v), want (instruction, true)", startedBy, admitted)
	}
}

func (f *settlementFixture) assertNoNextRound(t *testing.T, wantRefused api.WorkerRoundNextRefused) {
	t.Helper()
	rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
	testutil.FailErr(t, "rounds", err)
	if len(rounds) != 1 || rounds[0].NextRound != 0 || rounds[0].NextRefused != wantRefused {
		t.Fatalf("rounds = %+v, want one round with next_refused=%q", rounds, wantRefused)
	}
}

// An instruction sent after a stop starts one round when the stopped round
// settles, on every path that settles a canceled round, and clears the stop.
func TestInstructionAfterStopStartsOneRound(t *testing.T) {
	t.Run("running_round", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		f.startReadRound(t)
		before := f.instruct(t, "before-stop", "earlier waiting instruction")
		f.requestStop(t)
		f.fence(t)
		after := f.instruct(t, "after-stop", "stop that and do this")

		// The stop stays recorded until settlement admits the round.
		f.assertStopRecordedAt(t, before)
		f.settleStopped(t)
		f.assertInstructionRound(t, before, after)

		testutil.FailErr(t, "repeat finish canceled", f.q.FinishCanceled(t.Context(), "job-1", nil))
		f.assertInstructionRound(t, before, after)
	})

	t.Run("pending_round_stopped_at_once", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		_, err := f.q.Enqueue(t.Context(), api.WorkerTask{
			ID:              "job-1",
			ProjectID:       testdbseed.DefaultProjectID,
			ParentSessionID: f.coord.SessionID,
			ChildSessionID:  f.child.SessionID,
			AgentType:       "repo-researcher",
			Prompt:          "initial work",
			Brief:           "Inspect parser",
			ExecutionTarget: api.ExecutionTargetLocal,
			Scope:           &api.TaskScope{Mode: api.TaskScopeModeRead},
		})
		testutil.FailErr(t, "enqueue job-1", err)
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-1"}, f.worker.WorkerID, workerrecords.RoundSpec{
			JobID: "job-1", StartedBy: api.WorkerRoundStartedByDispatch, ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit round 1", err)
		f.requestStop(t)
		after := f.instruct(t, "after-stop", "redirect immediately")

		testutil.FailErr(t, "immediate cancel", f.q.Cancel(t.Context(), "job-1", nil))
		f.assertInstructionRound(t, after)
	})

	t.Run("host_fences_the_job_again", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		f.startReadRound(t)
		f.requestStop(t)
		after := f.instruct(t, "after-stop", "stop that and do this")
		f.fence(t)
		f.fence(t)

		// Fencing is the host's act, so it does not move the stop past the instruction.
		f.assertStopRecordedAt(t, 0)
		f.settleStopped(t)
		f.assertInstructionRound(t, after)
	})
}

// Without a showable instruction sent after the latest stop, or with the round
// refused, the stopped round is followed by nothing and the stop stays.
func TestStoppedWorkerStaysStopped(t *testing.T) {
	t.Run("instruction_was_already_waiting", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		f.startReadRound(t)
		before := f.instruct(t, "before-stop", "sent before stop")
		f.requestStop(t)
		f.fence(t)
		testutil.FailErr(t, "finish canceled", f.q.FinishCanceled(t.Context(), "job-1", nil))

		f.assertNoNextRound(t, "")
		f.assertStopRecordedAt(t, before)
		f.assertOutstanding(t, before)
	})

	t.Run("instruction_cannot_be_shown", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		f.startReadRound(t)
		f.requestStop(t)
		f.fence(t)
		after := f.instruct(t, "after-stop", "screened after stop")
		testutil.FailErr(t, "block instruction", f.records.Messages.RecordBlock(t.Context(), f.child, f.worker.WorkerID, after, workerrecords.BlockReasonScreened))
		testutil.FailErr(t, "finish canceled", f.q.FinishCanceled(t.Context(), "job-1", nil))

		f.assertNoNextRound(t, "")
		f.assertStopRecordedAt(t, 0)
	})

	t.Run("coordinator_stopped_again_after_the_instruction", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		f.startReadRound(t)
		f.requestStop(t)
		f.fence(t)
		between := f.instruct(t, "between-stops", "do this instead")
		f.requestStop(t)
		f.settleStopped(t)

		f.assertNoNextRound(t, "")
		f.assertStopRecordedAt(t, between)
		f.assertOutstanding(t, between)
	})

	t.Run("next_round_refused", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		f.check = func(context.Context, SettlementAdmissionRequest) (api.WorkerRoundNextRefused, error) {
			return api.WorkerRoundNextRefusedSpendLimit, nil
		}
		f.startReadRound(t)
		f.requestStop(t)
		f.fence(t)
		after := f.instruct(t, "after-stop", "new direction")
		testutil.FailErr(t, "finish canceled", f.q.FinishCanceled(t.Context(), "job-1", nil))

		f.assertNoNextRound(t, api.WorkerRoundNextRefusedSpendLimit)
		f.assertStopRecordedAt(t, 0)
		f.assertOutstanding(t, after)
	})
}

// A stop that lands after a job is queued and before its round is admitted
// leaves no open round behind, however far the stop got, and the worker takes
// its next round.
func TestStopBetweenQueueingAndAdmissionBeginsNoRound(t *testing.T) {
	for name, stop := range map[string]func(*settlementFixture) error{
		"requested": func(f *settlementFixture) error {
			_, err := f.q.RequestCancellation(t.Context(), "job-1")
			return err
		},
		"settled": func(f *settlementFixture) error { return f.q.Cancel(t.Context(), "job-1", nil) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			enqueue := func(jobID string) {
				_, err := f.q.Enqueue(t.Context(), api.WorkerTask{
					ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: f.coord.SessionID, ChildSessionID: f.child.SessionID,
					AgentType: "repo-researcher", Prompt: "work", Brief: "Inspect parser", Status: api.WorkerStatusHeld,
					ExecutionTarget: api.ExecutionTargetLocal, Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
				})
				testutil.FailErr(t, "enqueue "+jobID, err)
			}
			admit := func(jobID string) error {
				_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + jobID}, f.worker.WorkerID, workerrecords.RoundSpec{
					JobID: jobID, Instruction: "carry on", ExecutionTarget: "local",
				})
				return err
			}
			enqueue("job-1")
			testutil.FailErr(t, "stop", stop(f))
			if err := admit("job-1"); !errors.Is(err, workerrecords.ErrJobEnded) {
				t.Fatalf("admit a stopped job = %v, want %v", err, workerrecords.ErrJobEnded)
			}
			f.assertOutstanding(t)

			enqueue("job-2")
			testutil.FailErr(t, "admit the next round", admit("job-2"))
			rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
			testutil.FailErr(t, "rounds", err)
			if len(rounds) != 1 || rounds[0].JobID != "job-2" {
				t.Fatalf("rounds = %+v, want one on job-2", rounds)
			}
		})
	}
}

// The coordinator's own stop accounts for the result it ends. A stop by anyone
// else, or one whose following instruction was refused, still waits for it.
func TestCoordinatorStopAccountsForItsResult(t *testing.T) {
	for _, tc := range []struct {
		name          string
		byCoordinator bool
		refused       bool
		want          bool
	}{
		{"coordinator", true, false, true},
		{"someone else", false, false, false},
		{"coordinator, then a refused instruction", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			f.startReadRound(t)
			if tc.byCoordinator {
				f.requestStop(t)
			}
			f.fence(t)
			if tc.refused {
				f.check = func(context.Context, SettlementAdmissionRequest) (api.WorkerRoundNextRefused, error) {
					return api.WorkerRoundNextRefusedSpendLimit, nil
				}
				f.instruct(t, "after-stop", "new direction")
			}
			f.settleStopped(t)

			summary, err := f.records.ReadStateSummary(t.Context(), f.coord, f.worker.WorkerID)
			testutil.FailErr(t, "state summary", err)
			if summary.LatestResult == nil {
				t.Fatal("stopped round has no result")
			}
			if got := summary.LatestResultDisp.AccountedAt != ""; got != tc.want {
				t.Fatalf("accounted = %v, want %v", got, tc.want)
			}
		})
	}
}

// Stopping a worker that is asking removes its unanswered question, so its
// next round does not suspend on it.
func TestStopRemovesTheWorkersQuestion(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.claimRound(t, "job-1")
	q := db.New(f.db)
	testutil.FailErr(t, "ask", q.UpsertWorkerDecision(t.Context(), db.UpsertWorkerDecisionParams{
		ChildSessionID: "child", JobID: "job-1", DecisionJson: `{"question":"which parser?"}`, CreatedAt: "2026-11-14T00:00:00Z",
	}))
	won, err := f.queue.store.CancelJob(t.Context(), "job-1", nil, "")
	if err != nil || !won {
		t.Fatalf("cancel: won=%v err=%v", won, err)
	}
	if _, err := q.GetWorkerDecisionByJob(t.Context(), "job-1"); !db.IsNoRows(err) {
		t.Fatalf("question survived the stop: %v", err)
	}
}

// A round that a settlement starts has already heard how the round before it
// ended: its start in the event ledger is not before that round's end.
func TestSettledRoundsEventsPrecedeTheNextRound(t *testing.T) {
	f := newSettlementFixture(t, 4)
	f.startReadRound(t)
	f.requestStop(t)
	f.fence(t)
	f.instruct(t, "after-stop", "do this next")
	f.settleStopped(t)

	marks := func(jobID string) (started, settled int64) {
		t.Helper()
		var end sql.NullInt64
		testutil.FailErr(t, "event bounds of "+jobID, f.db.QueryRowContext(t.Context(),
			`SELECT started_global_seq, settled_global_seq FROM task_event_watermarks WHERE task_id = ? AND session_id = ?`,
			jobID, f.coord.SessionID).Scan(&started, &end))
		return started, end.Int64
	}
	started, settled := marks("job-1")
	next, nextSettled := marks(NextRoundJobID("job-1"))
	if settled <= started || next < settled || nextSettled != 0 {
		t.Fatalf("round 1 spans events %d to %d and round 2 starts at %d (end %d); want round 2 to start open, at or after round 1's end", started, settled, next, nextSettled)
	}
}

// roundEnd is one way the store settles the round of job-1.
type roundEnd struct {
	name   string
	settle func(t *testing.T, f *settlementFixture, claimed *api.WorkerTask) error
}

// everyRoundEnd crosses what a finished round declares with whether another is
// refused and whether an instruction waits, and adds the failed and stopped rounds.
func everyRoundEnd() []roundEnd {
	ends := []roundEnd{
		{"failed", func(t *testing.T, f *settlementFixture, claimed *api.WorkerTask) error {
			_, err := f.q.store.FailJob(t.Context(), claimed, "boom", nil, nil, "", "")
			return err
		}},
		{"stopped", func(t *testing.T, f *settlementFixture, _ *api.WorkerTask) error {
			f.requestStop(t)
			f.fence(t)
			return f.q.FinishCanceled(t.Context(), "job-1", nil)
		}},
		{"stopped, then instructed", func(t *testing.T, f *settlementFixture, _ *api.WorkerTask) error {
			f.requestStop(t)
			f.fence(t)
			f.instruct(t, "after-stop", "do this instead")
			return f.q.FinishCanceled(t.Context(), "job-1", nil)
		}},
	}
	for _, summary := range api.AllWorkerSummaryStatusValues() {
		if summary == api.WorkerSummaryStatusNeedsDecision {
			continue // the round is suspended, not settled
		}
		for _, leg := range api.AllCompletionLegStatusValues() {
			for _, refused := range []api.WorkerRoundNextRefused{"", api.WorkerRoundNextRefusedSpendLimit} {
				for _, instructed := range []bool{false, true} {
					ends = append(ends, roundEnd{
						fmt.Sprintf("%s, leg %s, refused %q, instructed %v", summary, leg, refused, instructed),
						func(t *testing.T, f *settlementFixture, claimed *api.WorkerTask) error {
							f.check = func(context.Context, SettlementAdmissionRequest) (api.WorkerRoundNextRefused, error) {
								return refused, nil
							}
							if instructed {
								f.instruct(t, "waiting", "and then this")
							}
							_, err := f.q.store.CompleteJob(t.Context(), claimed.ID, api.WorkerResult{
								Status: string(summary), Provenance: api.WorkerResultProvenanceCompleteLeg,
								CompletionReport: &api.WorkerCompletionReport{LegStatus: leg},
							}, claimed.ClaimToken, "", false, "", "", "")
							return err
						},
					})
				}
			}
		}
	}
	return ends
}

// roundFinishes reads the finish events the coordinator sees, and what the
// stored records say the round's result asks of it.
func (f *settlementFixture) roundFinishes(t *testing.T) ([]recordrelations.EventsRow, workerstate.ResultStanding) {
	t.Helper()
	tx, err := f.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	testutil.FailErr(t, "begin read", err)
	defer func() { _ = tx.Rollback() }()
	events, err := questionrelations.ReadEvents(t.Context(), questionrelations.ReaderContext{Tx: tx, Reach: recordrelations.Reach{
		Topology: recordrelations.Topology{SessionID: f.coord.SessionID},
		Kinds:    map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true},
	}}, recordrelations.Request{Equal: map[string]any{"kind": "worker_finished"}})
	testutil.FailErr(t, "read finishes", err)
	standings, err := workeroutcomes.ResultStandings(t.Context(), tx, []string{"job-1"})
	testutil.FailErr(t, "read standing", err)
	return events, standings["job-1"]
}

// A round's finish names its worker and round and says what the stored records
// say its result asks of the coordinator. The next round starts after it.
func TestRoundFinishSaysWhatItsResultAsks(t *testing.T) {
	reached := map[workerstate.ResultStanding]bool{}
	for _, end := range everyRoundEnd() {
		t.Run(end.name, func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			claimed := f.seedAndClaim(t, api.WorkerTask{ID: "job-1", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}, nil)
			testutil.FailErr(t, "settle", end.settle(t, f, claimed))

			finishes, standing := f.roundFinishes(t)
			if len(finishes) != 1 {
				t.Fatalf("finishes = %+v, want one", finishes)
			}
			got := finishes[0]
			if got.Reason == nil || *got.Reason != string(standing) {
				t.Fatalf("finish %+v, want reason %q", got, standing)
			}
			if got.WorkerId == nil || *got.WorkerId != f.worker.WorkerID || got.Round == nil || *got.Round != 1 {
				t.Fatalf("finish %+v, want round 1 of %s", got, f.worker.WorkerID)
			}
			reached[standing] = true

			var nextStart sql.NullInt64
			testutil.FailErr(t, "read next round's start", f.db.QueryRowContext(t.Context(),
				`SELECT MIN(started_seq) FROM task_visible_watermarks WHERE task_id = ? AND visible_epoch = ?`,
				NextRoundJobID("job-1"), got.Epoch).Scan(&nextStart))
			if nextStart.Valid != (standing == workerstate.StandingContinues) {
				t.Fatalf("next round started = %v with reason %q", nextStart.Valid, standing)
			}
			if nextStart.Valid && nextStart.Int64 < got.Seq {
				t.Fatalf("next round starts at %d, before the finish at %d", nextStart.Int64, got.Seq)
			}
		})
	}
	for _, standing := range workerstate.ResultStandings() {
		if !reached[standing] {
			t.Errorf("no round ends with reason %q", standing)
		}
	}
}

// A settlement that does not commit reports no finish.
func TestRolledBackSettlementReportsNoFinish(t *testing.T) {
	f := newSettlementFixture(t, 4)
	claimed := f.seedAndClaim(t, api.WorkerTask{ID: "job-1", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}, nil)
	_, err := f.db.ExecContext(t.Context(), `CREATE TRIGGER refuse_next_round BEFORE INSERT ON worker_rounds
		WHEN NEW.ordinal > 1 BEGIN SELECT RAISE(ABORT, 'no next round'); END`)
	testutil.FailErr(t, "refuse the next round", err)
	complete := func() error {
		_, err := f.q.store.CompleteJob(t.Context(), claimed.ID, api.WorkerResult{
			Status: string(api.WorkerSummaryStatusPartial), Provenance: api.WorkerResultProvenanceCompleteLeg,
			CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusPartial},
		}, claimed.ClaimToken, "", false, "", "", "")
		return err
	}
	if complete() == nil {
		t.Fatal("settlement committed without its next round")
	}
	if finishes, _ := f.roundFinishes(t); len(finishes) != 0 {
		t.Fatalf("finishes = %+v after a rollback", finishes)
	}

	_, err = f.db.ExecContext(t.Context(), `DROP TRIGGER refuse_next_round`)
	testutil.FailErr(t, "allow the next round", err)
	testutil.FailErr(t, "settle again", complete())
	if finishes, _ := f.roundFinishes(t); len(finishes) != 1 {
		t.Fatalf("finishes = %+v, want one", finishes)
	}
}
