package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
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

const stopReason = "no longer needed"

// requestStop records a new stop by the coordinator.
func (f *settlementFixture) requestStop(t *testing.T) {
	t.Helper()
	_, err := f.records.RequestStop(t.Context(), f.coord, workerrecords.Op{ID: uuid.NewString()}, f.worker.WorkerID, stopReason)
	testutil.FailErr(t, "request stop", err)
}

// personStops records a new stop by a person, which fences the job.
func (f *settlementFixture) personStops(t *testing.T) {
	t.Helper()
	_, err := f.q.RequestCancellation(t.Context(), "job-1", workerrecords.NewStop(workerrecords.StopByPerson, stopReason))
	testutil.FailErr(t, "request cancellation", err)
}

// hideStops makes every read of a recorded stop fail, or work again.
func (f *settlementFixture) hideStops(t *testing.T, hidden bool) {
	t.Helper()
	statement := `ALTER TABLE hidden_stops RENAME TO worker_stops`
	if hidden {
		statement = `ALTER TABLE worker_stops RENAME TO hidden_stops`
	}
	_, err := f.db.ExecContext(t.Context(), statement)
	testutil.FailErr(t, "rename the stops", err)
}

// fence interrupts the job for the stop it already has.
func (f *settlementFixture) fence(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "stop execution", f.q.StopExecution(t.Context(), "job-1"))
}

func (f *settlementFixture) settleStopped(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "finish canceled", f.q.FinishCanceled(t.Context(), "job-1", &api.WorkerResult{
		Status:     string(api.WorkerStatusCanceled),
		Provenance: api.WorkerResultProvenanceStopped,
	}))
}

// assertLastStopAt checks the message sequence of the job's latest stop.
func (f *settlementFixture) assertLastStopAt(t *testing.T, wantSeq int64) {
	t.Helper()
	stop, err := workerrecords.ReadJobStop(t.Context(), db.New(f.db), "job-1")
	testutil.FailErr(t, "read stop", err)
	if stop == nil || stop.MessageSeq != wantSeq {
		t.Fatalf("stop = %+v, want the latest at seq %d", stop, wantSeq)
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
// one round, opened by the given instructions, which nobody stopped.
func (f *settlementFixture) assertInstructionRound(t *testing.T, wantOpening ...int64) {
	t.Helper()
	rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
	testutil.FailErr(t, "rounds", err)
	wantJob := NextRoundJobID("job-1")
	if len(rounds) != 2 || rounds[0].NextRound != 2 || rounds[0].NextRefused != "" ||
		rounds[1].JobID != wantJob || rounds[1].StartedBy != api.WorkerRoundStartedByInstruction {
		t.Fatalf("rounds = %+v, want round 1 next=2 and round 2 job=%s started_by=instruction", rounds, wantJob)
	}
	stop, err := workerrecords.ReadJobStop(t.Context(), db.New(f.db), wantJob)
	testutil.FailErr(t, "read stop of round 2", err)
	if stop != nil {
		t.Fatalf("round 2 inherited a stop: %+v", stop)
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
// settles, on every path that settles a canceled round.
func TestInstructionAfterStopStartsOneRound(t *testing.T) {
	t.Run("running_round", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		f.startReadRound(t)
		before := f.instruct(t, "before-stop", "earlier waiting instruction")
		f.requestStop(t)
		f.fence(t)
		after := f.instruct(t, "after-stop", "stop that and do this")

		// The stop stays recorded until settlement admits the round.
		f.assertLastStopAt(t, before)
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

	t.Run("host_carries_out_the_same_stop_again", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		f.startReadRound(t)
		f.requestStop(t)
		after := f.instruct(t, "after-stop", "stop that and do this")
		f.fence(t)
		f.fence(t)

		// Carrying a stop out is not another stop, so the instruction still follows it.
		f.assertLastStopAt(t, 0)
		f.settleStopped(t)
		f.assertInstructionRound(t, after)
	})
}

// Without a showable instruction sent after the latest stop, or with the round
// refused, the stopped round is followed by nothing.
func TestStoppedWorkerStaysStopped(t *testing.T) {
	t.Run("instruction_was_already_waiting", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		f.startReadRound(t)
		before := f.instruct(t, "before-stop", "sent before stop")
		f.requestStop(t)
		f.fence(t)
		testutil.FailErr(t, "finish canceled", f.q.FinishCanceled(t.Context(), "job-1", nil))

		f.assertNoNextRound(t, "")
		f.assertLastStopAt(t, before)
		f.assertOutstanding(t, before)
	})

	t.Run("instruction_cannot_be_shown", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		f.startReadRound(t)
		f.requestStop(t)
		f.fence(t)
		after := f.instruct(t, "after-stop", "screened after stop")
		_, err := f.records.Messages.RecordOutcomes(t.Context(), f.child, workerrecords.MessageOutcomes{Screened: []workerrecords.MessageRef{{WorkerID: f.worker.WorkerID, Seq: after}}}, "")
		testutil.FailErr(t, "block instruction", err)
		testutil.FailErr(t, "finish canceled", f.q.FinishCanceled(t.Context(), "job-1", nil))

		f.assertNoNextRound(t, "")
		f.assertLastStopAt(t, 0)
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
		f.assertLastStopAt(t, between)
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
		f.assertLastStopAt(t, 0)
		f.assertOutstanding(t, after)
	})
}

// A stop that lands after a job is queued and before its round is admitted
// leaves no open round behind, however far the stop got, and the worker takes
// its next round.
func TestStopBetweenQueueingAndAdmissionBeginsNoRound(t *testing.T) {
	for name, stop := range map[string]func(*settlementFixture) error{
		"requested": func(f *settlementFixture) error {
			_, err := f.q.RequestCancellation(t.Context(), "job-1", askedByPerson())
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

// stopEvent is one thing that happens while a round runs.
type stopEvent string

const (
	instructed      stopEvent = "instruction"
	coordinatorStop stopEvent = "coordinator stops"
	personStop      stopEvent = "person stops"
)

// roundEnding is how the round's turn ends after those events. A restart ends
// it without a word from the worker. In the last two the events happen while
// the host already ends the round as failed.
type roundEnding string

const (
	endsPartial  roundEnding = "partial result"
	endsComplete roundEnding = "complete result"
	endsReported roundEnding = "report of a stopped round"
	endsFailing  roundEnding = "failing turn"
	endsWaiting  roundEnding = "waiting for a command"
	endsAsking   roundEnding = "question"
	endsRestart  roundEnding = "restart"
	endsForGood  roundEnding = "failure that is not tried again"
	endsUnread   roundEnding = "failure while stops cannot be read"
)

func (e roundEnding) duringFailure() bool { return e == endsForGood || e == endsUnread }

// historyExecutor runs a round's events and ends it.
type historyExecutor struct {
	during func()
	ending roundEnding
	aborts int
}

func (e *historyExecutor) Execute(context.Context, api.WorkerTask, WorkerRunContext) (api.WorkerResult, error) {
	if !e.ending.duringFailure() {
		e.during()
	}
	switch e.ending {
	case endsForGood, endsUnread:
		return api.WorkerResult{}, &PermanentExecutionError{Err: errors.New("the round cannot go on")}
	case endsPartial:
		return partialDeliveredResult("part 1"), nil
	case endsComplete:
		result := partialDeliveredResult("all of it")
		result.CompletionReport.LegStatus = "complete"
		return result, nil
	case endsReported:
		return api.WorkerResult{Status: string(api.WorkerStatusCanceled), Provenance: api.WorkerResultProvenanceStopped}, nil
	case endsWaiting:
		return api.WorkerResult{Status: string(api.WorkerStatusWaiting)}, nil
	case endsAsking:
		return api.WorkerResult{Status: string(api.WorkerSummaryStatusNeedsDecision)}, nil
	default:
		return api.WorkerResult{}, errors.New("the closing turn was interrupted")
	}
}

func (e *historyExecutor) AbortWorkerRuntime(context.Context, api.WorkerTask) error {
	e.aborts++
	if e.aborts == 1 && e.ending.duringFailure() {
		e.during()
	}
	return nil
}

// stopHistories lists every order of up to three events.
func stopHistories() [][]stopEvent {
	histories := [][]stopEvent{nil}
	level := histories
	for range 3 {
		var next [][]stopEvent
		for _, h := range level {
			for _, e := range []stopEvent{instructed, coordinatorStop, personStop} {
				next = append(next, append(slices.Clone(h), e))
			}
		}
		histories = append(histories, next...)
		level = next
	}
	return histories
}

// A stop ends the job it was given for, whoever asked, however often, and
// however that job's turn ends: the job never runs again. Unless its result
// overtook the stop, it is canceled and says why once. What follows depends only
// on the last stop: every instruction accepted after it opens a round, and
// nothing else does.
func TestAStopEndsItsJobAndNotWhatWasAskedAfterIt(t *testing.T) {
	for _, history := range stopHistories() {
		for _, ending := range []roundEnding{endsPartial, endsComplete, endsReported, endsFailing, endsWaiting, endsAsking, endsRestart, endsForGood, endsUnread} {
			stopped, fenced, after := false, false, 0
			for _, e := range history {
				switch e {
				case instructed:
					after++
				default:
					stopped, after = true, 0
					fenced = fenced || e == personStop
				}
			}
			if !stopped {
				// Nothing here is about a round that nobody stopped.
				continue
			}
			name := fmt.Sprint(history, " then ", ending)
			t.Run(name, func(t *testing.T) {
				f := newSettlementFixture(t, 4)
				f.startReadRound(t)
				task, ok := f.q.reads.Get("job-1")
				if !ok {
					t.Fatal("round 1 has no job")
				}
				var instructions []int64
				during := func() {
					for i, e := range history {
						switch e {
						case instructed:
							instructions = append(instructions, f.instruct(t, fmt.Sprint("instruction-", i), fmt.Sprint("instruction ", i)))
						case coordinatorStop:
							f.requestStop(t)
						case personStop:
							f.personStops(t)
						}
					}
					if ending == endsUnread {
						f.hideStops(t, true)
					}
				}
				if ending == endsRestart {
					during()
				} else {
					poller := NewLocalWorkerPoller(f.q, f.q.reads, &historyExecutor{during: during, ending: ending}, DefaultWorkersConfig(), discardOutcomeRecorder{})
					poller.terminalRetryMin = time.Millisecond
					poller.execute(t.Context(), task)
				}
				if ending == endsUnread {
					if job, ok := f.q.reads.Get("job-1"); !ok || job.Status != api.WorkerStatusRunning {
						t.Fatalf("the job is %+v, want it left until its stop can be read", job)
					}
					f.hideStops(t, false)
				}
				// A new host knows only what is recorded.
				expireCancellationClaim(t, f.q, "job-1")
				restarted := NewSQLServices(f.db, 4).Queue
				SetSettlementContinuation(restarted, f.records, nil)
				_, err := restarted.RecoverExpiredClaims(t.Context())
				testutil.FailErr(t, "recover after a restart", err)

				want := api.WorkerStatusCanceled
				if !fenced && (ending == endsPartial || ending == endsComplete) {
					want = api.WorkerStatusComplete
				}
				job, ok := restarted.reads.Get("job-1")
				if !ok || job.Status != want || job.Result == nil {
					t.Fatalf("the stopped job is %+v, want it %s with a result", job, want)
				}
				// The worker's own report of a stopped round takes the place of the host's.
				if want == api.WorkerStatusCanceled && ending != endsReported && strings.Count(job.Result.Summary, stopReason) != 1 {
					t.Fatalf("the canceled job says %q, want its reason once", job.Result.Summary)
				}
				if after == 0 {
					f.assertNoNextRound(t, "")
					f.assertOutstanding(t, instructions...)
					return
				}
				f.assertInstructionRound(t, instructions...)
			})
		}
	}
}

// The coordinator's stop of a running worker is there for its closing turn
// until the round settles. A repeated request is the same stop.
func TestARequestedStopHoldsUntilItsRoundSettles(t *testing.T) {
	f := newSettlementFixture(t, 4)
	f.startReadRound(t)
	requested := func() (string, bool) {
		t.Helper()
		reason, ok, err := f.records.RequestedStop(t.Context(), "child")
		testutil.FailErr(t, "read requested stop", err)
		return reason, ok
	}
	if _, ok := requested(); ok {
		t.Fatal("a stop is requested before anyone asked")
	}
	op := workerrecords.Op{ID: "stop-1"}
	stop := func() {
		t.Helper()
		_, err := f.records.RequestStop(t.Context(), f.coord, op, f.worker.WorkerID, stopReason)
		testutil.FailErr(t, "request stop", err)
	}
	stop()
	after := f.instruct(t, "after-stop", "do this instead")
	stop()
	f.assertLastStopAt(t, after-1)
	if reason, ok := requested(); !ok || reason != stopReason {
		t.Fatalf("requested stop = %q %v", reason, ok)
	}
	f.settleStopped(t)
	if _, ok := requested(); ok {
		t.Fatal("the stop outlived its round")
	}
	f.assertInstructionRound(t, after)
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

// A stopped round that no executor holds never runs again. After a restart its
// host settles it with the coordinator's reason.
func TestAStoppedIdleRoundIsSettledAfterARestart(t *testing.T) {
	for _, status := range []api.WorkerStatus{api.WorkerStatusPending, api.WorkerStatusWaiting, api.WorkerStatusHeld} {
		t.Run(string(status), func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			f.startReadRound(t)
			_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = ?, lease_expires_at = NULL WHERE id = 'job-1'`, string(status))
			testutil.FailErr(t, "leave the round idle", err)
			f.requestStop(t)

			restarted := NewSQLServices(f.db, 4).Queue
			if _, err := restarted.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal}); err == nil {
				t.Fatal("a stopped round was claimed")
			}
			_, err = restarted.RecoverExpiredClaims(t.Context())
			testutil.FailErr(t, "recover after restart", err)
			job, ok := restarted.reads.Get("job-1")
			if !ok || job.Status != api.WorkerStatusCanceled || job.Result == nil || !strings.Contains(job.Result.Summary, stopReason) {
				t.Fatalf("stopped round = %+v", job)
			}
		})
	}
}

// A worker that is started again after its stop closes out instead of working.
func TestAStoppedWorkerClosesOutWhenItRunsAgain(t *testing.T) {
	mgr, queue, exec, _ := newExecutionStack(t)
	parent, err := mgr.Chats.CreateForProject(t.Context(), testdbseed.DefaultProjectID, api.SessionPostureBuild)
	testutil.FailErr(t, "create parent", err)
	coordinator := workerrecords.Actor{SessionID: parent.ID, Role: workerrecords.RoleCoordinator, PrincipalID: parent.ID}
	jobID, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: parent.ID, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(),
		AgentType: "repo-researcher", Prompt: "survey", Brief: "survey", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue", err)
	w, err := mgr.WorkerRecords.CreateWorker(t.Context(), coordinator, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "surveyor", AgentType: "repo-researcher", ScopeMode: "read"})
	testutil.FailErr(t, "create worker", err)
	_, err = mgr.WorkerRecords.AdmitRound(t.Context(), coordinator, workerrecords.Op{ID: "admit"}, w.WorkerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: string(api.ExecutionTargetLocal)})
	testutil.FailErr(t, "admit round", err)
	claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	_, err = mgr.WorkerRecords.RequestStop(t.Context(), coordinator, workerrecords.Op{ID: "stop"}, w.WorkerID, stopReason)
	testutil.FailErr(t, "stop", err)

	result, err := exec.Execute(t.Context(), *claimed, WorkerRunContext{ProjectDir: claimed.WorkspacePath})
	testutil.FailErr(t, "run the stopped worker", err)
	if result.Status != string(api.WorkerStatusCanceled) {
		t.Fatalf("result = %+v, want a canceled round", result)
	}
}
