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
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workspace"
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
	_, err := f.records.RequestStop(t.Context(), f.coord, workerrecords.Op{ID: uuid.NewString()}, f.worker.WorkerID, stopReason, false)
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

// A stop alone wakes nobody. An instruction sent after it that no round can take
// goes back to the coordinator, live and after a restart.
func TestARefusedInstructionAfterAStopReachesTheCoordinator(t *testing.T) {
	for name, instructed := range map[string]bool{"stop alone": false, "refused instruction": true} {
		t.Run(name, func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			f.check = func(context.Context, SettlementAdmissionRequest) (workerstate.NextRefusal, error) {
				return workerstate.NextRefusal{Reason: api.WorkerRoundNextRefusedWriteOverlap}, nil
			}
			f.startReadRound(t)
			f.requestStop(t)
			f.fence(t)
			var want api.WorkerRoundNextRefused
			if instructed {
				f.instruct(t, "after-stop", "do this instead")
				want = api.WorkerRoundNextRefusedWriteOverlap
			}
			f.settleStopped(t)
			f.assertNoNextRound(t, want)

			owed, err := owedresults.Open(t.Context(), f.db, f.coord.SessionID)
			testutil.FailErr(t, "read owed results", err)
			if (len(owed) == 1) != instructed {
				t.Fatalf("the coordinator is owed %+v, want the round = %v", owed, instructed)
			}

			tx, err := f.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			testutil.FailErr(t, "begin", err)
			defer func() { _ = tx.Rollback() }()
			standings, err := workeroutcomes.ReadResultStandings(t.Context(), tx, []string{"job-1"})
			testutil.FailErr(t, "read the recorded standing", err)
			if standing := standings["job-1"]; standing.Kind != workeroutcomes.StandingKnown || standing.Standing.StartsCoordinatorTurn() != instructed {
				t.Fatalf("recorded standing = %+v", standing)
			}
		})
	}
}

// A stopped job whose scope or files cannot be read ends without a next round, which would have had
// rights and files nobody gave it. Its waiting instruction is refused, and other workers go on.
func TestAnUnreadableStoppedJobStartsNoRound(t *testing.T) {
	for column, damage := range map[string]string{"scope_json": `[]`, "files_json": `{}`} {
		t.Run(column, func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			for i := 1; i <= 3; i++ {
				job := fmt.Sprintf("job-%d", i)
				if i > 1 {
					f.child.SessionID, f.child.PrincipalID = "child-"+job, "child-"+job
					testdbseed.InsertChildSession(t, f.db, f.child.SessionID, "coord")
					created, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-" + job}, workerrecords.WorkerSpec{
						Name: "w" + job, AgentType: "implementer", ScopeMode: "write", ChildSessionID: f.child.SessionID,
					})
					testutil.FailErr(t, "create worker", err)
					f.worker = created
				}
				f.seedAndClaim(t, api.WorkerTask{
					ID: job, ChildSessionID: f.child.SessionID, Files: []string{job + ".go"},
					Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{job + ".go"}},
				}, nil)
				f.requestStop(t)
				testutil.FailErr(t, "stop execution", f.q.StopExecution(t.Context(), job))
				f.instruct(t, "after-stop-"+job, "do this instead")
			}
			_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET `+column+` = ? WHERE id = 'job-2'`, damage)
			testutil.FailErr(t, "damage the second job", err)

			for i := 1; i <= 3; i++ {
				job := fmt.Sprintf("job-%d", i)
				testutil.FailErr(t, "finish "+job, f.q.FinishCanceled(t.Context(), job, &api.WorkerResult{
					Status: string(api.WorkerStatusCanceled), Provenance: api.WorkerResultProvenanceStopped,
				}))
				round, found, err := f.records.RoundByJob(t.Context(), job)
				testutil.FailErr(t, "read the round of "+job, err)
				next, started, err := f.q.reads.ReadTask(t.Context(), NextRoundJobID(job))
				testutil.FailErr(t, "read the next round of "+job, err)
				if i == 2 {
					if !found || round.SettledAt == "" || round.NextRefused != api.WorkerRoundNextRefusedInstructionsUnreadable || started {
						t.Errorf("damaged round = %+v, next started = %v", round, started)
					}
					continue
				}
				if !started || !next.EffectiveScope().IsWrite() || !slices.Equal(next.Scope.Paths, []string{job + ".go"}) || !slices.Equal(next.Files, []string{job + ".go"}) {
					t.Errorf("next round of %s = %+v", job, next)
				}
			}
			tx, err := f.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			testutil.FailErr(t, "begin", err)
			defer func() { _ = tx.Rollback() }()
			standings, err := workeroutcomes.ReadResultStandings(t.Context(), tx, []string{"job-1", "job-2", "job-3"})
			testutil.FailErr(t, "read the recorded standings", err)
			for job, told := range map[string]bool{"job-1": false, "job-2": true, "job-3": false} {
				if standing := standings[job]; standing.Kind != workeroutcomes.StandingKnown || standing.Standing.StartsCoordinatorTurn() != told {
					t.Errorf("standing of %s = %+v", job, standing)
				}
			}
		})
	}
}

// The stopped round's one card in the coordinator's transcript says what became
// of the instruction sent after the stop, which only the settlement decides.
func TestAStoppedRoundsCardShowsItsSettlement(t *testing.T) {
	for name, refused := range map[string]api.WorkerRoundNextRefused{"admitted": "", "refused": api.WorkerRoundNextRefusedWriteOverlap} {
		t.Run(name, func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			f.check = func(context.Context, SettlementAdmissionRequest) (workerstate.NextRefusal, error) {
				return workerstate.NextRefusal{Reason: refused}, nil
			}
			claimed := f.seedAndClaim(t, api.WorkerTask{ID: "job-1", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}, nil)

			transcripts := store.NewSQL(f.db.(db.ReadHandle))
			host := session.NewHost(transcripts, session.Models{Client: llm.NewMockProvider(testMockConfig(t)), Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
			host.SetWorkerQueue(f.q.reads, f.q, f.q.Branches)
			host.Workers.Results.SetProofs(&coordinatorView{})
			host.Workers.Results.SetWorkflowSource(&coordinatorView{})
			runner := &fakePromptRunner{promptWorker: func(context.Context, string, string, string) (*promptresult.Result, error) {
				f.requestStop(t)
				f.instruct(t, "after-stop", "do this instead")
				return &promptresult.Result{}, nil
			}}
			exec := NewLocalWorkerExecutor(host.Workers, f.q, host.Workspace, runner, host.Runner.Transcript, runner, f.records, host.Workers.Cancellations)
			exec.SetPromptInjects(testInjectRenderer(t))
			coordinator := &invariantMockSessions{}
			poller := NewLocalWorkerPoller(f.q, f.q.reads, exec, DefaultWorkersConfig(),
				&SessionOutcomeBridge{Workers: coordinator, Results: host.Workers.Results})
			poller.execute(t.Context(), claimed)
			testutil.FailErr(t, "deliver", poller.Outcomes.DeliverPending(t.Context()))

			messages, err := transcripts.Transcript.GetMessages(t.Context(), "coord")
			testutil.FailErr(t, "read the coordinator's transcript", err)
			var cards []*api.WorkerSummaryMeta
			for _, message := range messages {
				if message.WorkerSummary != nil {
					cards = append(cards, message.WorkerSummary)
				}
			}
			wantNext := 2
			if refused != "" {
				wantNext = 0
			}
			if len(cards) != 1 || cards[0].NextRound != wantNext || cards[0].NextRefused != refused || !strings.Contains(cards[0].Envelope, stopReason) {
				t.Fatalf("cards = %+v, want one with next_round=%d next_refused=%q and the stop's reason", cards, wantNext, refused)
			}
		})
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
		f.check = func(context.Context, SettlementAdmissionRequest) (workerstate.NextRefusal, error) {
			return workerstate.NextRefusal{Reason: api.WorkerRoundNextRefusedSpendLimit}, nil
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
// The result of a stopped worker gives the reason that the last request for a
// stop gave. The host's own fence asks for nothing new.
func TestAStoppedResultGivesTheLastReasonAsked(t *testing.T) {
	for name, c := range map[string]struct {
		again    workerrecords.Stop
		reported bool
	}{
		"coordinator without a reason": {workerrecords.NewStop(workerrecords.StopByCoordinator, ""), false},
		"person without a reason":      {workerrecords.NewStop(workerrecords.StopByPerson, ""), false},
		"host ends the job":            {workerrecords.NewStop(workerrecords.StopByHost, ""), true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			f.startReadRound(t)
			f.requestStop(t)
			_, err := f.q.RequestCancellation(t.Context(), "job-1", c.again)
			testutil.FailErr(t, "stop again", err)
			f.fence(t)
			testutil.FailErr(t, "finish canceled", f.q.FinishCanceled(t.Context(), "job-1", nil))
			task, ok := f.q.reads.Get("job-1")
			if !ok || task.Result == nil || strings.Contains(task.Result.Summary, stopReason) != c.reported {
				t.Fatalf("result = %+v, want the first reason reported: %v", task.Result, c.reported)
			}
		})
	}
}

func TestStopBetweenQueueingAndAdmissionBeginsNoRound(t *testing.T) {
	for name, stop := range map[string]func(*settlementFixture) error{
		"requested": func(f *settlementFixture) error {
			_, err := f.q.RequestCancellation(t.Context(), "job-1", workerrecords.NewStop(workerrecords.StopByPerson, ""))
			return err
		},
		"settled": func(f *settlementFixture) error { return f.q.Cancel(t.Context(), "job-1", nil) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			enqueue := func(jobID string) {
				_, err := f.q.Enqueue(t.Context(), api.WorkerTask{
					ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: f.coord.SessionID, ChildSessionID: f.child.SessionID,
					AgentType: "repo-researcher", Prompt: "work", Brief: "Inspect parser", Status: api.WorkerStatusHeld, HoldReason: string(workerstate.HeldByPause),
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
				f.check = func(context.Context, SettlementAdmissionRequest) (workerstate.NextRefusal, error) {
					return workerstate.NextRefusal{Reason: api.WorkerRoundNextRefusedSpendLimit}, nil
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
		_, err := f.records.RequestStop(t.Context(), f.coord, op, f.worker.WorkerID, stopReason, false)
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

// If a stop and a new instruction arrive between the loop's stop check and
// preparing the request, the stopped round neither sees nor marks that
// instruction read, and settlement starts the next round with it.
func TestPostStopInstructionIsNotShownOrMarkedReadByOldRound(t *testing.T) {
	f := newSettlementFixture(t, 4)
	f.startReadRound(t)

	before := f.instruct(t, "before-stop", "still for round 1")
	_, err := f.records.RequestStop(t.Context(), f.coord, workerrecords.Op{ID: "stop-border"}, f.worker.WorkerID, stopReason, false)
	testutil.FailErr(t, "request stop", err)
	after := f.instruct(t, "after-stop", "for round 2 only")

	page, err := f.records.Messages.ListOutstanding(t.Context(), f.child, f.worker.WorkerID, workerrecords.OutstandingOptions{
		Limit:                workerrecords.MaxPageMessages,
		MaxBytes:             workerrecords.MaxHistoryPageBytes,
		ExcludeRoundOpenings: true,
	})
	testutil.FailErr(t, "list outstanding after stop", err)
	if len(page.Messages) != 1 || page.Messages[0].Seq != before {
		t.Fatalf("outstanding messages = %+v, want only pre-stop seq %d (never post-stop %d)", page.Messages, before, after)
	}

	// Even if a caller passes both seqs to RecordOutcomes, only the pre-stop message
	// is marked read; the post-stop instruction stays unread for round 2.
	inserted, err := f.records.Messages.RecordOutcomes(t.Context(), f.child, workerrecords.MessageOutcomes{Presented: []workerrecords.MessageRef{
		{WorkerID: f.worker.WorkerID, Seq: before},
		{WorkerID: f.worker.WorkerID, Seq: after},
	}}, "resp-closing")
	testutil.FailErr(t, "record reads", err)
	if inserted != 1 {
		t.Fatalf("inserted reads = %d, want 1 (post-stop message must stay unread)", inserted)
	}

	f.settleStopped(t)
	f.assertInstructionRound(t, after)
}

func (f *settlementFixture) claimContinuation(t *testing.T) (*api.WorkerTask, *api.WorkerTask) {
	t.Helper()
	// Round 1 (A): partial leg settles and admits continuation round 2 (B).
	claimedA := f.seedAndClaim(t, api.WorkerTask{
		ID: "job-a", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}, nil)
	compA, err := f.q.store.CompleteJob(t.Context(), deliveryPending, claimedA.ID, partialDeliveredResult("part 1"), claimedA.ClaimToken, "", "", "", "")
	testutil.FailErr(t, "complete job-a", err)
	if !compA.Committed || compA.NextJobID == "" || compA.NextRound != 2 {
		t.Fatalf("job-a completion = %+v, want continuation round 2", compA)
	}
	testutil.FailErr(t, "deliver job-a", f.q.MarkOutcomeDelivered(t.Context(), "job-a"))

	claimedB, err := f.q.ClaimNext(t.Context(), ClaimRequest{
		ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim job-b", err)
	return claimedA, claimedB
}

func (f *settlementFixture) openUnrelatedRound(t *testing.T, claimedB *api.WorkerTask) {
	t.Helper()
	compB, err := f.q.store.CompleteJob(t.Context(), deliveryPending, claimedB.ID, api.WorkerResult{
		Status:           string(api.WorkerSummaryStatusComplete),
		Provenance:       api.WorkerResultProvenanceCompleteLeg,
		CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusComplete, Brief: "done"},
	}, claimedB.ClaimToken, "", "", "", "")
	testutil.FailErr(t, "complete job-b", err)
	if !compB.Committed || compB.NextRound != 0 {
		t.Fatalf("job-b completion = %+v, want terminal round with no successor", compB)
	}
	testutil.FailErr(t, "deliver job-b", f.q.MarkOutcomeDelivered(t.Context(), claimedB.ID))

	// Round 3 (C): opened separately by a new instruction after the gap.
	testutil.FailErr(t, "insert job-c", f.q.store.InsertTask(t.Context(), api.WorkerTask{
		ID: "job-c", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "implementer", Prompt: "new task", Brief: "Separate work", ExecutionTarget: api.ExecutionTargetLocal,
	}))
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-c"}, f.worker.WorkerID, workerrecords.RoundSpec{
		JobID: "job-c", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "separate work",
	})
	testutil.FailErr(t, "admit round 3", err)
}

type stopReserve struct {
	*workspace.Manager
	release func()
}

func (r stopReserve) ReleaseSpaceReserve() bool {
	r.release()
	return true
}

func TestLateStopEndsAtSettlementGap(t *testing.T) {
	for _, timing := range []string{"before stop", "after rollback"} {
		t.Run(timing, func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			first, next := f.claimContinuation(t)
			stop := workerrecords.NewStop(workerrecords.StopByPerson, "")
			if timing == "before stop" {
				f.openUnrelatedRound(t, next)
			} else {
				// Force SQLITE_FULL on the stop insert without filling the volume.
				_, err := f.db.ExecContext(t.Context(), "PRAGMA max_page_count=1")
				testutil.FailErr(t, "cap the store at its current size", err)
				stop.Reason = strings.Repeat("x", 1<<20)
				f.q.Branches.SetWorkerWorkspaceManager(stopReserve{Manager: &workspace.Manager{}, release: func() {
					_, err := f.db.ExecContext(t.Context(), "PRAGMA max_page_count=1048576")
					testutil.FailErr(t, "release reserve", err)
					f.openUnrelatedRound(t, next)
				}})
			}

			// Reading B would mean a rolled-back stop had selected a target.
			svc := CancelService{Queue: f.q, Tasks: unreadableJob{WorkerTasks: f.q.reads, id: next.ID}}
			_, err := svc.cancelImmediate(t.Context(), first, "coord", stop)
			roundsAssertRejectCode(t, err, policycode.WorkerCancelTerminal.String())
			for _, id := range []string{next.ID, "job-c"} {
				if _, ok, err := f.q.reads.ReadTask(t.Context(), id); err != nil || !ok {
					t.Fatalf("expected %s to exist, err=%v", id, err)
				}
				if got, err := workerrecords.ReadJobStop(t.Context(), db.New(f.db), id); err != nil || got != nil {
					t.Fatalf("stop on %s = %+v, err=%v", id, got, err)
				}
			}
		})
	}
}

func TestLateStopFailedCommitDoesNotWinClaim(t *testing.T) {
	f := newSettlementFixture(t, 4)
	_, next := f.claimContinuation(t)
	_, err := f.db.ExecContext(t.Context(), `CREATE TABLE stop_check (
		job TEXT REFERENCES worker_jobs(id) DEFERRABLE INITIALLY DEFERRED
	);
	CREATE TRIGGER fail_stop_commit AFTER INSERT ON worker_stops
	BEGIN INSERT INTO stop_check VALUES ('absent'); END;`)
	testutil.FailErr(t, "defer failure until commit", err)
	won, err := f.q.RequestClaimCancellation(t.Context(), next)
	if err == nil || won {
		t.Fatalf("failed claim cancellation = (%v, %v), want false and a commit error", won, err)
	}
}

type missingJob struct {
	WorkerTasks
	id string
}

func (r missingJob) ReadTask(ctx context.Context, id string) (*api.WorkerTask, bool, error) {
	if id == r.id {
		return nil, false, nil
	}
	return r.WorkerTasks.ReadTask(ctx, id)
}

func TestLateStopReportsMissingContinuation(t *testing.T) {
	f := newSettlementFixture(t, 4)
	first, next := f.claimContinuation(t)
	svc := CancelService{Queue: f.q, Tasks: missingJob{WorkerTasks: f.q.reads, id: next.ID}}
	_, err := svc.cancelImmediate(t.Context(), first, "coord", workerrecords.NewStop(workerrecords.StopByPerson, ""))
	roundsAssertRejectCode(t, err, policycode.WorkerCancelNotFound.String())
}

var errStoppedMidWithdrawal = errors.New("the host ended during the withdrawal")

// holdRound gives the worker a round that waits for its paused run.
func (f *settlementFixture) holdRound(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "insert held job", f.q.store.InsertTask(t.Context(), api.WorkerTask{
		ID: "job-1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "implementer", Brief: "Ship the parser", Prompt: "Implement part 1", ExecutionTarget: api.ExecutionTargetLocal,
		Status: api.WorkerStatusHeld, HoldReason: pauseHold(api.WorkerStatusHeld), Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}))
	_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit"}, f.worker.WorkerID, workerrecords.RoundSpec{
		JobID: "job-1", StartedBy: api.WorkerRoundStartedByDispatch, ExecutionTarget: string(api.ExecutionTargetLocal),
	})
	testutil.FailErr(t, "admit round", err)
}

func (f *settlementFixture) withdraw(t *testing.T, cancel func(context.Context, string) error) (workerops.Stop, error) {
	t.Helper()
	return f.stop(t, workerrecords.Op{ID: "withdraw"}, stopReason, cancel)
}

// stop records a stop and then ends its round with cancel, unless the round has
// settled.
func (f *settlementFixture) stop(t *testing.T, op workerrecords.Op, reason string, cancel func(context.Context, string) error) (workerops.Stop, error) {
	t.Helper()
	ctx := t.Context()
	var out workerops.Stop
	err := db.InTx(ctx, f.db, db.New(f.db), nil, func(_ *db.Queries, tx *sql.Tx) (err error) {
		out, err = newOpsForFixture(f).StopTx(ctx, tx, f.coord, op, f.worker.WorkerID, reason)
		return err
	})
	if err != nil || out.JobID == "" {
		return out, err
	}
	round, found, err := f.records.RoundByJob(ctx, out.JobID)
	if err != nil || !found || round.SettledAt != "" {
		return out, err
	}
	return out, cancel(ctx, out.JobID)
}

func (f *settlementFixture) cancelRound(ctx context.Context, jobID string) error {
	_, err := (&CancelService{Queue: f.q, Tasks: f.q.reads}).CancelForSession(ctx, "coord", jobID, stopReason)
	return err
}

func (f *settlementFixture) assertWithdrawn(t *testing.T) {
	t.Helper()
	w, err := f.records.Worker(t.Context(), f.coord, f.worker.WorkerID)
	testutil.FailErr(t, "read worker", err)
	if w.ClosedAt == "" || w.ClosedReason != stopReason {
		t.Fatalf("withdrawn worker = %+v", w)
	}
	unexpected := func(_ context.Context, jobID string) error {
		t.Errorf("repeating the withdrawal stopped %s again", jobID)
		return nil
	}
	if stop, err := f.withdraw(t, unexpected); err != nil || !stop.Withdrawn {
		t.Fatalf("repeated withdrawal = %+v, %v", stop, err)
	}
}

// A withdrawal asked for once is finished by whatever settles the round it
// stops: the call itself, the same call again, or the host after a restart.
func TestAWithdrawalFinishesHoweverItsRoundSettles(t *testing.T) {
	interrupted := func(context.Context, string) error { return errStoppedMidWithdrawal }
	for name, finish := range map[string]func(*testing.T, *settlementFixture){
		"same call": func(t *testing.T, f *settlementFixture) {
			stop, err := f.withdraw(t, f.cancelRound)
			testutil.FailErr(t, "withdraw", err)
			if !stop.Withdrawn || stop.JobID != "job-1" {
				t.Fatalf("stop = %+v", stop)
			}
		},
		"repeated call": func(t *testing.T, f *settlementFixture) {
			if _, err := f.withdraw(t, interrupted); !errors.Is(err, errStoppedMidWithdrawal) {
				t.Fatalf("interrupted withdrawal: %v", err)
			}
			stop, err := f.withdraw(t, f.cancelRound)
			testutil.FailErr(t, "withdraw again", err)
			if !stop.Withdrawn || stop.JobID != "job-1" {
				t.Fatalf("stop = %+v", stop)
			}
		},
		"settled before the answer": func(t *testing.T, f *settlementFixture) {
			if _, err := f.withdraw(t, func(ctx context.Context, jobID string) error {
				testutil.FailErr(t, "stop round", f.cancelRound(ctx, jobID))
				return errStoppedMidWithdrawal
			}); !errors.Is(err, errStoppedMidWithdrawal) {
				t.Fatalf("interrupted withdrawal: %v", err)
			}
		},
		"restart": func(t *testing.T, f *settlementFixture) {
			if _, err := f.withdraw(t, interrupted); !errors.Is(err, errStoppedMidWithdrawal) {
				t.Fatalf("interrupted withdrawal: %v", err)
			}
			f.q = NewSQLServices(f.db, 4).Queue
			f.records = workerrecords.New(f.db)
			SetSettlementContinuation(f.q, f.records, func(context.Context, SettlementAdmissionRequest) (workerstate.NextRefusal, error) {
				return workerstate.NextRefusal{}, nil
			})
			_, err := f.q.RecoverExpiredClaims(t.Context())
			testutil.FailErr(t, "recover after the restart", err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			f.holdRound(t)
			finish(t, f)
			f.assertNoNextRound(t, "")
			f.assertWithdrawn(t)
		})
	}

	t.Run("planned worker", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		planned, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "plan"}, workerrecords.WorkerSpec{
			Name: "planned", AgentType: "implementer", ScopeMode: "write", DelegationID: "delegation", LegID: "leg",
		})
		testutil.FailErr(t, "plan worker", err)
		f.worker = planned
		stop, err := f.withdraw(t, func(context.Context, string) error { return errStoppedMidWithdrawal })
		if err != nil || !stop.Withdrawn || stop.JobID != "" {
			t.Fatalf("stop = %+v, %v", stop, err)
		}
		f.assertWithdrawn(t)
	})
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

func TestStoppedRoundsWithKeptChangesOpenAReadablePromotion(t *testing.T) {
	for _, status := range []api.WorkerStatus{api.WorkerStatusFailed, api.WorkerStatusCanceled} {
		t.Run(string(status), func(t *testing.T) {
			ctx := t.Context()
			f := newSettlementFixture(t, 1)
			claimed := f.seedAndClaim(t, api.WorkerTask{ID: "job", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}, nil)
			kept := keptChanges{checkpointID: "kept"}
			var won bool
			var err error
			if status == api.WorkerStatusFailed {
				won, _, err = f.q.store.FailJob(ctx, claimed, "boom", nil, kept, "")
			} else {
				won, err = f.q.store.CancelJob(ctx, claimed.ID, nil, kept)
			}
			if err != nil || !won {
				t.Fatalf("settle round = %v, %v", won, err)
			}
			tx, err := f.db.BeginTx(ctx, nil)
			testutil.FailErr(t, "read promotion", err)
			defer func() { _ = tx.Rollback() }()
			rc := questionrelations.ReaderContext{Tx: tx, Reach: recordrelations.Reach{
				Topology: recordrelations.Topology{SessionID: f.coord.SessionID},
				Kinds:    map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true},
			}}
			events, _, err := questionrelations.ReadEvents(ctx, rc, recordrelations.Request{Equal: map[string]any{"kind": "promotion_opened"}})
			testutil.FailErr(t, "read promotions opened", err)
			if len(events) != 1 || events[0].RequirementId == nil {
				t.Fatalf("promotions opened = %+v, want one for the stopped round", events)
			}
			id := *events[0].RequirementId
			reqs, _, err := questionrelations.ReadRequirements(ctx, rc, recordrelations.Request{Equal: map[string]any{"id": id}})
			testutil.FailErr(t, "read requirement", err)
			if len(reqs) != 1 || reqs[0].State != string(questionledgers.ReqOpen) {
				t.Fatalf("requirement %s = %+v, want open", id, reqs)
			}
		})
	}
}

func TestPersonStopClosesUnstartedWorkerAndKeepsStartedWorkerOpen(t *testing.T) {
	t.Run("held round 1 closes worker", func(t *testing.T) {
		ctx := t.Context()
		f := newSettlementFixture(t, 1)
		f.holdRound(t)
		svc := &CancelService{Queue: f.q, Tasks: f.q.reads}
		first, err := svc.CancelJob(ctx, "job-1", "not needed")
		testutil.FailErr(t, "person stop held worker", err)
		w, err := f.records.Worker(ctx, f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "read worker", err)
		if w.ClosedAt == "" || w.ClosedReason != "not needed" {
			t.Fatalf("worker after person stop of held round 1 = %+v, want closed with reason", w)
		}
		second, err := svc.CancelJob(ctx, "job-1", "again")
		testutil.FailErr(t, "second person stop", err)
		if second.JobID != first.JobID || second.Status != first.Status || second.Result.Summary != first.Result.Summary {
			t.Fatalf("second stop = %+v, want %+v", second, first)
		}
	})

	t.Run("pending round 1 closes worker with default withdrawn reason", func(t *testing.T) {
		ctx := t.Context()
		f := newSettlementFixture(t, 1)
		testutil.FailErr(t, "insert pending job", f.q.store.InsertTask(ctx, api.WorkerTask{
			ID: "job-pending", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
			AgentType: "implementer", Brief: "Ship the parser", Prompt: "Implement part 1", ExecutionTarget: api.ExecutionTargetLocal,
			Status: api.WorkerStatusPending, Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		}))
		_, err := f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "admit-pending"}, f.worker.WorkerID, workerrecords.RoundSpec{
			JobID: "job-pending", StartedBy: api.WorkerRoundStartedByDispatch, ExecutionTarget: string(api.ExecutionTargetLocal),
		})
		testutil.FailErr(t, "admit pending round", err)
		svc := &CancelService{Queue: f.q, Tasks: f.q.reads}
		_, err = svc.CancelJob(ctx, "job-pending", "")
		testutil.FailErr(t, "person stop pending worker", err)
		w, err := f.records.Worker(ctx, f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "read worker", err)
		if w.ClosedAt == "" || w.ClosedReason != workerrecords.CloseWithdrawn {
			t.Fatalf("worker after person stop of pending round 1 = %+v, want closed withdrawn", w)
		}
	})

	t.Run("started round 1 stays open", func(t *testing.T) {
		ctx := t.Context()
		f := newSettlementFixture(t, 1)
		claimed := f.seedAndClaim(t, api.WorkerTask{ID: "job-started"}, nil)
		svc := &CancelService{Queue: f.q, Tasks: f.q.reads}
		_, err := svc.CancelJob(ctx, claimed.ID, "pause")
		testutil.FailErr(t, "person stop started worker", err)
		w, err := f.records.Worker(ctx, f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "read worker", err)
		if w.ClosedAt != "" {
			t.Fatalf("started worker was closed on person stop: %+v", w)
		}
	})

	t.Run("requeued after answered question stays open", func(t *testing.T) {
		ctx := t.Context()
		f := newSettlementFixture(t, 1)
		claimed := f.seedAndClaim(t, api.WorkerTask{ID: "job-asked"}, nil)
		_, putErr := sessiondecisions.NewSQL(f.db).Put(ctx, api.WorkerDecisionRequest{
			ChildSessionID: claimed.ChildSessionID,
			WorkerID:       claimed.ID,
			Question:       "Choose the contract",
			Options:        []string{"A", "B"},
		})
		testutil.FailErr(t, "put decision", putErr)
		won, err := f.q.Complete(ctx, claimed, api.WorkerResult{
			Status:  string(api.WorkerSummaryStatusNeedsDecision),
			Summary: "Waiting for a decision",
		})
		testutil.FailErr(t, "suspend for decision", err)
		if !won {
			t.Fatal("suspend claim lost")
		}
		resumed, err := db.New(f.db).ResumeWorkerJobDecision(ctx, db.ResumeWorkerJobDecisionParams{
			ID:             claimed.ID,
			ChildSessionID: db.NullString(claimed.ChildSessionID),
		})
		testutil.FailErr(t, "resume after answered question", err)
		if resumed != 1 {
			t.Fatalf("resumed rows = %d, want 1", resumed)
		}
		requeued, ok := f.q.reads.Get(claimed.ID)
		if !ok || requeued.Status != api.WorkerStatusPending || requeued.StartedAt != nil || requeued.Attempt != 1 {
			t.Fatalf("requeued job = %+v, want pending with nil started_at and attempt=1", requeued)
		}
		svc := &CancelService{Queue: f.q, Tasks: f.q.reads}
		_, err = svc.CancelJob(ctx, claimed.ID, "stop before reclaim")
		testutil.FailErr(t, "person stop after answered question", err)
		w, err := f.records.Worker(ctx, f.coord, f.worker.WorkerID)
		testutil.FailErr(t, "read worker", err)
		if w.ClosedAt != "" {
			t.Fatalf("worker that worked before answered question was closed on person stop: %+v", w)
		}
	})
}

func TestSecondStopWithFirstJobIDStopsFollowingRound(t *testing.T) {
	for _, tc := range []struct {
		name      string
		byPerson  bool
		wantState api.WorkerStatus
	}{
		{name: "person stop", byPerson: true, wantState: api.WorkerStatusCanceled},
		{name: "coordinator stop", byPerson: false, wantState: api.WorkerStatusRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newSettlementFixture(t, 4)
			f.startReadRound(t)
			f.requestStop(t)
			f.fence(t)
			f.instruct(t, "after-stop", "continue with round 2")
			f.settleStopped(t)
			testutil.FailErr(t, "deliver job-1", f.q.MarkOutcomeDelivered(ctx, "job-1"))

			nextJobID := NextRoundJobID("job-1")
			claimedNext, err := f.q.ClaimNext(ctx, ClaimRequest{
				ProjectID:       testdbseed.DefaultProjectID,
				ClaimedBy:       "test",
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "claim round 2", err)
			if claimedNext == nil || claimedNext.ID != nextJobID {
				t.Fatalf("claimed round 2 = %+v, want %s", claimedNext, nextJobID)
			}

			svc := &CancelService{Queue: f.q, Tasks: f.q.reads}
			var res api.WorkerCancelResult
			if tc.byPerson {
				res, err = svc.CancelJob(ctx, "job-1", "second stop")
			} else {
				res, err = svc.CancelForSession(ctx, f.coord.SessionID, "job-1", "second stop")
			}
			testutil.FailErr(t, "second stop with first job id", err)
			if res.JobID != nextJobID || res.Status != tc.wantState {
				t.Fatalf("second stop = (%s, %s), want (%s, %s)", res.JobID, res.Status, nextJobID, tc.wantState)
			}
			stop, err := workerrecords.ReadJobStop(ctx, db.New(f.db), nextJobID)
			testutil.FailErr(t, "read stop of round 2", err)
			if stop == nil {
				t.Fatalf("round 2 (%s) has no recorded stop after second stop on job-1", nextJobID)
			}
		})
	}
}
