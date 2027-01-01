package loopwake_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	endingSession = "waiting-session"
	endingJob     = "waiting-job"
	endingResult  = `{"program_id":"program-1","state":"completed","stdout":"done\n"}`
	stoppedResult = `{"program_id":"program-1","state":"interrupted","stdout":"start\n"}`
)

// endingFixture is one session, a chat's or a worker's, whose waits the engine's pass asks for.
type endingFixture struct {
	t        *testing.T
	worker   bool
	database *db.Store
	// faults is the database as the engine sees it.
	faults   *testdbfixture.FailOnce
	waits    *awaitstore.Store
	watches  *watch.Store
	records  *workerrecords.Store
	workerID string
	queue    *worker.SQLQueue
	tasks    *worker.TaskReads
	loop     *loopwake.LoopEngine
	resumed  []loopwake.WaitDelivery
	stops    int
	// stopping holds a command's stop open, if set.
	stopping chan struct{}
	// chat is what the session's transcript holds, by message ID; chatErr is
	// why it cannot be read.
	chat    map[string]string
	chatErr error
	// visible counts the session's visible waits: opened, not yet ended.
	visible atomic.Int32
	// stop ends what the running engine does for its waits.
	stop context.CancelFunc
	// workers is what the session's workers do now.
	workers    workeroutcomes.ParentReading
	overlayDue bool
	// owed holds the finished results no turn has shown.
	owed []loopwake.OwedResult
	// commandDone holds once the background command has ended.
	commandDone bool
	// program is the parked command, if the session waits on one.
	program tools.ParkedProgram
	// probed marks a wait whose condition the engine asks for itself.
	probed bool
	// opened counts the results that turns opened with.
	opened int
	// host changes what the engine asks its host, if set.
	host func(*loopwake.LoopDeps)
	// unbegun is a delivery whose receipt is stored and whose turn has not begun.
	unbegun loopwake.WaitDelivery
}

// finish records a finished result the session is owed and asks for its turn.
func (f *endingFixture) finish(wake anchor.ID, subject string) {
	f.owed = append(f.owed, loopwake.OwedResult{Wake: wake, Subject: subject, EndsWait: true, StartsTurn: true})
	f.loop.Owed.Ask(f.t.Context(), endingSession)
}

// ask is a read the host makes for the engine.
func (f *endingFixture) ask(ctx context.Context) error {
	var answer int
	return f.faults.QueryRowContext(ctx, `SELECT 1`).Scan(&answer)
}

func newEndingFixture(t *testing.T, ofWorker bool) *endingFixture {
	t.Helper()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	database := testdbfixture.Open(t, "store.db")
	faults := &testdbfixture.FailOnce{Handle: database}
	f := &endingFixture{
		t: t, worker: ofWorker, database: database, faults: faults, waits: &awaitstore.Store{DB: faults},
		records: workerrecords.New(database), chat: map[string]string{}, workers: workeroutcomes.ParentReading{Known: true},
	}
	if !ofWorker {
		testdbseed.InsertSession(t, database, endingSession, testdbseed.DefaultProjectID)
		f.start()
		return f
	}
	testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
	const at = "2026-11-14T00:00:00Z"
	f.exec(`INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, endingSession, testdbseed.DefaultProjectID, at, at, at)
	f.exec(`INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES (?, ?, 'coord', ?, 'implementer', 'running', 'p', 'b', ?)`, endingJob, testdbseed.DefaultProjectID, endingSession, at)
	w, err := f.records.CreateWorker(t.Context(), coordinatorActor, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "builder", AgentType: "implementer", ScopeMode: "write", ChildSessionID: endingSession})
	testutil.FailErr(t, "create worker", err)
	f.workerID = w.WorkerID
	_, err = f.records.AdmitRound(t.Context(), coordinatorActor, workerrecords.Op{ID: "admit"}, f.workerID, workerrecords.RoundSpec{JobID: endingJob, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)
	f.start()
	return f
}

var coordinatorActor = workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}

// start begins an engine over the stored state, as a restarted host does.
func (f *endingFixture) start() {
	f.t.Helper()
	f.queue, f.tasks = workertest.OnDatabase(f.t, f.faults, 1)
	f.loop = loopwake.NewLoopEngine()
	f.loop.Subscriptions.SetWaitStore(f.waits)
	f.watches = watch.NewStore(f.faults, nil, func(context.Context, watch.Registration) (bool, watch.AuthorityReason, error) { return true, "", nil })
	f.loop.Subscriptions.SetWatchStore(f.watches)
	deps := loopwake.LoopDeps{
		IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
		Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		ParentWorkerReading: func(ctx context.Context, _ *api.Session) (workeroutcomes.ParentReading, error) {
			if err := f.ask(ctx); err != nil {
				return workeroutcomes.ParentReading{}, err
			}
			return f.workers, nil
		},
		GetSession: func(ctx context.Context, _ string) (*api.Session, error) {
			return &api.Session{ID: endingSession, Status: api.SessionStatusIdle}, f.ask(ctx)
		},
		HasMessage: func(ctx context.Context, _, messageID string) (bool, error) {
			_, has := f.chat[messageID]
			return has, errors.Join(f.chatErr, f.ask(ctx))
		},
		LoopWakeSignalDeps: loopwake.LoopWakeSignalDeps{
			WorkerName: func(ctx context.Context, _ string) (string, error) { return "builder", f.ask(ctx) },
			OwedResults: func(ctx context.Context, _ string) ([]loopwake.OwedResult, error) {
				if err := f.ask(ctx); err != nil {
					return nil, err
				}
				return f.owed, nil
			},
			JobOwed:                   func(ctx context.Context, _, jobID string) (bool, error) { return jobID == "job-1", f.ask(ctx) },
			HostWakeOverlayPromoteDue: func(ctx context.Context, _ string) (bool, error) { return f.overlayDue, f.ask(ctx) },
		},
		LoopProcessDeps: loopwake.LoopProcessDeps{
			ProcessState:   func(string, string) (known, running bool) { return true, !f.commandDone },
			ProcessRunning: func(string, []string) bool { return !f.commandDone },
			ProcessReport:  func(string, string) (string, bool) { return endingResult, f.commandDone },
		},
		PublishWaitLease: func(_ context.Context, _ string, lease loopwake.WaitLease) {
			if lease.Active {
				f.visible.Add(1)
				return
			}
			f.visible.Add(-1)
		},
		RunWaitResume: func(ctx context.Context, _ string, delivery loopwake.WaitDelivery) (*promptresult.Result, error) {
			if err := f.ask(ctx); err != nil {
				return nil, err
			}
			f.chat[delivery.LeaseID], f.owed = delivery.Condition.Report, nil
			if err := delivery.Admitted(); err != nil {
				return nil, err
			}
			f.unbegun = delivery
			return f.beginResumed(ctx)
		},
		RunPrompt: func(ctx context.Context, wake loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			if wake.ReceiptID == "" || wake.ReceiptID != f.unbegun.LeaseID {
				f.t.Errorf("a turn was asked for with %+v", wake)
				return nil, nil
			}
			return f.beginResumed(ctx)
		},
	}
	if f.host != nil {
		f.host(&deps)
	}
	f.loop.SetDeps(deps)
	loop := f.loop
	f.t.Cleanup(func() { loop.ForgetSession(context.Background(), endingSession) })
	f.queue.SetWaitLoop(loop.Subscriptions)
	f.watches.SetLeaseWakeHandler(func(ctx context.Context, lease awaitstore.Lease, winner awaitstore.Condition) {
		if lease.WorkerJobID == "" {
			loop.Deliveries.NotifyWatchLeaseResolved(ctx, lease.SessionID, lease.ID, winner)
		}
	})
}

// beginResumed begins the turn whose receipt is stored, if the store takes it.
func (f *endingFixture) beginResumed(ctx context.Context) (*promptresult.Result, error) {
	if err := f.ask(ctx); err != nil {
		return nil, loopwake.UnbegunTurn(f.unbegun.LeaseID, err)
	}
	f.resumed = append(f.resumed, f.unbegun)
	return &promptresult.Result{}, nil
}

func (f *endingFixture) exec(query string, args ...any) {
	f.t.Helper()
	_, err := f.database.ExecContext(f.t.Context(), query, args...)
	testutil.FailErr(f.t, "write the store", err)
}

// refused runs operation while the store refuses to end any wait.
func (f *endingFixture) refused(operation func()) {
	f.t.Helper()
	f.exec(`CREATE TRIGGER refuse BEFORE UPDATE ON wait_leases BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	operation()
	f.exec(`DROP TRIGGER refuse`)
}

func (f *endingFixture) park() tools.ParkedProgram {
	f.t.Helper()
	identity := tools.InvocationIdentity{SessionID: endingSession, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call", Agent: "implementer"}
	if f.worker {
		identity.WorkerJobID = endingJob
	}
	parked, err := loopwake.ProgramParking{Subscriptions: f.loop.Subscriptions}.ParkProgram(f.t.Context(),
		tools.ToolContext{Identity: identity, Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}}},
		tools.ProgramPark{
			ProgramID: "program-1", Reason: "sleep 600", Claim: func() bool { return true },
			Interrupt: func(context.Context) tools.ProgramReceipt {
				f.stops++
				if f.stopping != nil {
					<-f.stopping
				}
				return tools.ProgramReceipt{State: api.CommandProgramStateInterrupted, Result: stoppedResult}
			},
		})
	testutil.FailErr(f.t, "park the command", err)
	f.parkJob()
	return parked
}

func (f *endingFixture) parkJob() {
	if f.worker {
		f.exec(`UPDATE worker_jobs SET status = 'waiting' WHERE id = ?`, endingJob)
	}
}

func (f *endingFixture) instruct() workerrecords.MessageRef {
	f.t.Helper()
	instruction, err := f.records.AppendMessage(f.t.Context(), coordinatorActor, workerrecords.Op{ID: "instruct"}, f.workerID, workerrecords.MessageSpec{Body: "the server is up now"})
	testutil.FailErr(f.t, "store the instruction", err)
	return workerrecords.MessageRef{WorkerID: f.workerID, Seq: instruction.Seq}
}

// pass is what the engine repeats: nothing else happens to the wait.
func (f *endingFixture) pass() {
	f.t.Helper()
	_, err := f.queue.ResumeReadyWaits(f.t.Context())
	testutil.FailErr(f.t, "ask for the waits that are over", err)
	f.join()
}

// join waits for what a pass started beside itself.
func (f *endingFixture) join() {
	f.t.Helper()
	testutil.FailErr(f.t, "join the wait loop", f.loop.Waits.WaitSleepTimers(f.t.Context()))
	f.loop.Turns.WaitForAsyncTurns(f.t.Context())
}

// openTurn stores what a taking-over turn opens with, as the transcript does.
func (f *endingFixture) openTurn(refused error) error {
	return f.loop.Deliveries.DeliverEndedWaits(f.t.Context(), endingSession, func(ended loopwake.EndedWait) error {
		if refused != nil {
			return refused
		}
		if _, twice := f.chat[ended.MessageID]; twice {
			f.t.Errorf("wait %s was delivered twice", ended.MessageID)
		}
		f.chat[ended.MessageID] = ended.Condition.Report
		f.opened++
		return nil
	})
}

func (f *endingFixture) lease(conditions ...awaitstore.Condition) awaitstore.Lease {
	lease := awaitstore.Lease{
		SessionID: endingSession, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call", ProfileID: "implementer",
		Conditions: conditions,
	}
	if f.worker {
		lease.WorkerJobID = endingJob
	}
	return lease
}

func (f *endingFixture) armWait(deadline time.Time) string {
	f.t.Helper()
	lease := f.lease(awaitstore.Condition{Kind: "process_done", Handles: []string{"command-1"}})
	lease.Deadline = deadline
	armed, err := f.waits.Arm(f.t.Context(), lease)
	testutil.FailErr(f.t, "arm the wait", err)
	f.parkJob()
	return armed.ID
}

func (f *endingFixture) wait(leaseID string) (status string, winner awaitstore.Condition) {
	f.t.Helper()
	var raw sql.NullString
	testutil.FailErr(f.t, "read the wait", f.database.QueryRowContext(f.t.Context(), `SELECT status, winner_json FROM wait_leases WHERE id = ?`, leaseID).Scan(&status, &raw))
	if raw.String != "" {
		testutil.FailErr(f.t, "decode the winner", json.Unmarshal([]byte(raw.String), &winner))
	}
	return status, winner
}

// continues requires that the session goes on, once, with the ending of its wait.
func (f *endingFixture) continues(leaseID string) awaitstore.Condition {
	f.t.Helper()
	status, winner := f.wait(leaseID)
	if status != "resolved" {
		f.t.Fatalf("the wait is %s", status)
	}
	if !f.worker {
		if len(f.resumed) != 1 || f.resumed[0].LeaseID != leaseID || f.resumed[0].Condition.Report != winner.Report {
			f.t.Fatalf("the chat resumed with %+v", f.resumed)
		}
		return winner
	}
	job, found, err := f.tasks.ReadTask(f.t.Context(), endingJob)
	testutil.FailErr(f.t, "read the job", err)
	if !found || job.Status != api.WorkerStatusPending {
		f.t.Fatalf("the worker's job is %+v", job)
	}
	return winner
}

func forChatAndWorker(t *testing.T, run func(t *testing.T, f *endingFixture)) {
	t.Helper()
	for _, ofWorker := range []bool{false, true} {
		name := "chat"
		if ofWorker {
			name = "worker"
		}
		t.Run(name, func(t *testing.T) { run(t, newEndingFixture(t, ofWorker)) })
	}
}

func TestACommandsEndArrivesAfterTheStoreRefusedIt(t *testing.T) {
	forChatAndWorker(t, func(t *testing.T, f *endingFixture) {
		parked := f.park()
		f.refused(func() { parked.Settle(t.Context(), endingResult, nil, nil) })
		f.pass()
		if winner := f.continues(parked.LeaseID()); winner.Outcome != awaitstore.OutcomeCompleted || winner.Report != endingResult {
			t.Fatalf("the command ended with %+v", winner)
		}
		f.pass()
		f.continues(parked.LeaseID())
		if f.stops != 0 {
			t.Fatalf("a command that had ended was stopped %d times", f.stops)
		}
	})
}

func TestARefusedCommandsJobArrivesAfterTheStoreRefusedIt(t *testing.T) {
	forChatAndWorker(t, func(t *testing.T, f *endingFixture) {
		parked := f.park()
		started := 0
		f.refused(func() {
			testutil.FailErr(t, "go on as a job", parked.Promote(t.Context(), func() (tools.PromotedProgram, error) {
				started++
				return tools.PromotedProgram{Handle: "job-1", Result: "running"}, nil
			}))
		})
		f.pass()
		if winner := f.continues(parked.LeaseID()); winner.Outcome != awaitstore.OutcomeRunning || winner.Handle != "job-1" || started != 1 {
			t.Fatalf("after %d starts the command went on as %+v", started, winner)
		}
	})
}

// An instruction that nobody announces again still reaches a worker that waits,
// also when the engine restarts before it has woken the worker.
func TestAnInstructionArrivesAfterTheStoreRefusedToWakeItsWorker(t *testing.T) {
	for i := range 8 {
		program, instructedFirst, restarted := i&1 != 0, i&2 != 0, i&4 != 0
		t.Run(fmt.Sprintf("command=%t/instructed first=%t/restarted=%t", program, instructedFirst, restarted), func(t *testing.T) {
			f := newEndingFixture(t, true)
			var leaseID string
			wait := func() {
				if program {
					leaseID = f.park().LeaseID()
					return
				}
				leaseID = f.armWait(time.Time{})
			}
			if instructedFirst {
				f.instruct()
				wait()
			} else {
				wait()
				f.pass()
				if status, _ := f.wait(leaseID); status != "armed" || f.stops != 0 {
					t.Fatalf("the wait ended without an instruction: %s", status)
				}
				f.instruct()
			}
			// A restart loses the command, so its receipts tell how it ended.
			end, stops := awaitstore.Condition{Outcome: awaitstore.OutcomeInterrupted, Report: stoppedResult}, 1
			if restarted {
				f.takeUp()
				end, stops = awaitstore.Condition{Outcome: awaitstore.OutcomeCompleted, Report: endingResult}, 0
			} else {
				f.refused(func() {
					_, _ = f.queue.ResumeReadyWaits(t.Context())
					f.join()
				})
			}
			f.pass()
			f.pass()
			winner := f.continues(leaseID)
			if program && (winner.Outcome != end.Outcome || winner.Report != end.Report || f.stops != stops) {
				t.Fatalf("after %d stops the command ended with %+v", f.stops, winner)
			}
			if !program && winner.Kind != "instruction" {
				t.Fatalf("the wait ended with %+v", winner)
			}
		})
	}
}

func TestAReadInstructionLeavesItsWorkerWaiting(t *testing.T) {
	f := newEndingFixture(t, true)
	instruction := f.instruct()
	reader := workerrecords.Actor{SessionID: endingSession, Role: workerrecords.RoleWorker, PrincipalID: endingSession}
	_, err := f.records.Messages.RecordOutcomes(t.Context(), reader, workerrecords.MessageOutcomes{Presented: []workerrecords.MessageRef{instruction}}, "response")
	testutil.FailErr(t, "read the instruction", err)
	leaseID := f.armWait(time.Time{})
	f.pass()
	if status, winner := f.wait(leaseID); status != "armed" {
		t.Fatalf("the wait is %s with %+v", status, winner)
	}
}

// A command that is stopping is not stopped again, and the engine's close waits for it.
func TestACommandIsStoppedOnceAndJoinedAtClose(t *testing.T) {
	f := newEndingFixture(t, true)
	f.stopping = make(chan struct{})
	leaseID := f.park().LeaseID()
	f.instruct()
	for range 3 {
		_, err := f.queue.ResumeReadyWaits(t.Context())
		testutil.FailErr(t, "ask during the stop", err)
	}
	f.loop.Waits.StopSleepTimers()
	expired, cancel := context.WithCancel(t.Context())
	cancel()
	if err := f.loop.Waits.WaitSleepTimers(expired); err == nil {
		t.Fatal("the engine closed while a command was stopping")
	}
	close(f.stopping)
	f.join()
	if status, winner := f.wait(leaseID); status != "resolved" || winner.Report != stoppedResult || f.stops != 1 {
		t.Fatalf("after %d stops the wait is %s with %+v", f.stops, status, winner)
	}
}

// The turn that takes over a wait has its result at once; the wait is closed when the store allows it.
func TestAnInterruptedWaitIsClosedAfterTheStoreRefusedIt(t *testing.T) {
	for _, ended := range []bool{false, true} {
		t.Run(fmt.Sprintf("ended before=%t", ended), func(t *testing.T) {
			forChatAndWorker(t, func(t *testing.T, f *endingFixture) {
				parked, result := f.park(), map[bool]string{true: endingResult, false: stoppedResult}[ended]
				f.refused(func() {
					if ended {
						parked.Settle(t.Context(), endingResult, nil, nil)
					}
					f.loop.Waits.InterruptSleep(t.Context(), endingSession)
				})
				if err := f.openTurn(errors.New("the chat refused it")); err == nil {
					t.Fatal("the turn opened without the result")
				}
				testutil.FailErr(t, "open the turn", f.openTurn(nil))
				if f.chat[parked.LeaseID()] != result {
					t.Fatalf("the chat has %v", f.chat)
				}
				f.pass()
				if status, winner := f.wait(parked.LeaseID()); status != "interrupted" || winner.Report != result {
					t.Fatalf("the wait is %s with %+v", status, winner)
				}
				testutil.FailErr(t, "open the next turn", f.openTurn(nil))
				if stops := map[bool]int{true: 0, false: 1}[ended]; len(f.resumed) != 0 || f.stops != stops {
					t.Fatalf("after %d stops the chat resumed with %+v", f.stops, f.resumed)
				}
			})
		})
	}
}

// What a parked program reserved for its message stays reserved until that
// message is stored or never will be, whatever ends the wait, and is then
// released once.
func TestAProgramsReservationsEndWithItsMessage(t *testing.T) {
	for name, end := range map[string]func(t *testing.T, f *endingFixture, parked tools.ParkedProgram, reserve func(), reserved func() bool){
		"the program ends": func(t *testing.T, f *endingFixture, parked tools.ParkedProgram, reserve func(), _ func() bool) {
			reserve()
			parked.Settle(t.Context(), endingResult, nil, nil)
			f.join()
		},
		"an input interrupts it": func(t *testing.T, f *endingFixture, parked tools.ParkedProgram, reserve func(), reserved func() bool) {
			f.loop.Waits.InterruptSleep(t.Context(), endingSession)
			reserve()
			parked.Settle(t.Context(), endingResult, nil, nil)
			if err := f.openTurn(errors.New("the chat refused it")); err == nil || !reserved() {
				t.Fatalf("after a refused message (%v) the reservation holds: %t", err, reserved())
			}
			testutil.FailErr(t, "open the turn", f.openTurn(nil))
		},
		"its end is seen after its message": func(t *testing.T, f *endingFixture, _ tools.ParkedProgram, reserve func(), _ func() bool) {
			f.loop.Waits.InterruptSleep(t.Context(), endingSession)
			testutil.FailErr(t, "open the turn", f.openTurn(nil))
			reserve()
		},
		"the session goes": func(t *testing.T, f *endingFixture, _ tools.ParkedProgram, reserve func(), reserved func() bool) {
			f.loop.Waits.InterruptSleep(t.Context(), endingSession)
			reserve()
			if !reserved() {
				t.Fatal("the reservation ended with the wait")
			}
			f.loop.ForgetSession(t.Context(), endingSession)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, released := newEndingFixture(t, false), 0
			reserved := func() bool { return released == 0 }
			f.host = func(deps *loopwake.LoopDeps) {
				resume := deps.RunWaitResume
				deps.RunWaitResume = func(ctx context.Context, id string, delivery loopwake.WaitDelivery) (*promptresult.Result, error) {
					if !reserved() {
						t.Error("the reservation ended before the message was stored")
					}
					return resume(ctx, id, delivery)
				}
			}
			f.start()
			parked := f.park()
			end(t, f, parked, func() { parked.HoldUntilTold(func() { released++ }) }, reserved)
			if released != 1 {
				t.Fatalf("the reservation was released %d times", released)
			}
		})
	}
}

// After a restart only the chat can say whether it had the result of a wait that was never recorded as over.
func TestARestartAsksTheChatForAnInterruptedWait(t *testing.T) {
	for _, delivered := range []bool{false, true} {
		t.Run(fmt.Sprintf("delivered=%t", delivered), func(t *testing.T) {
			f := newEndingFixture(t, false)
			leaseID := f.park().LeaseID()
			f.exec(`CREATE TRIGGER refuse BEFORE UPDATE ON wait_leases BEGIN SELECT RAISE(ABORT, 'refused'); END`)
			f.loop.Waits.InterruptSleep(t.Context(), endingSession)
			if delivered {
				testutil.FailErr(t, "open the turn", f.openTurn(nil))
			}
			f.start()
			f.exec(`DROP TRIGGER refuse`)
			f.chatErr = errors.New("the chat cannot be read")
			testutil.FailErr(t, "recover the waits", loopwake.RecoverWaitLeases(t.Context(), f.loop.Subscriptions, f.waits))
			f.join()
			if status, _ := f.wait(leaseID); status != "armed" || len(f.resumed) != 0 {
				t.Fatalf("an unread chat decided the wait: %s", status)
			}
			f.chatErr = nil
			f.pass()
			f.pass()
			status, _ := f.wait(leaseID)
			if delivered && (status != "interrupted" || len(f.resumed) != 0) || !delivered && (status != "resolved" || len(f.resumed) != 1) {
				t.Fatalf("the wait is %s and the chat resumed %d times", status, len(f.resumed))
			}
		})
	}
}

// A wait without a command is over for a turn that takes over, and stays so when the store refuses it.
func TestAnInterruptedOrdinaryWaitIsClosedAfterTheStoreRefusedIt(t *testing.T) {
	forChatAndWorker(t, func(t *testing.T, f *endingFixture) {
		leaseID := f.armWait(time.Time{})
		f.refused(func() { f.loop.Waits.InterruptSleep(t.Context(), endingSession) })
		f.pass()
		if status, _ := f.wait(leaseID); status != "interrupted" {
			t.Fatalf("the wait is %s", status)
		}
	})
}

// What was held for an earlier wait does not end the next one.
func TestARefusedInterruptionLeavesTheNextWaitArmed(t *testing.T) {
	f := newEndingFixture(t, false)
	f.armWait(time.Time{})
	f.refused(func() { f.loop.Waits.InterruptSleep(t.Context(), endingSession) })
	next := f.park().LeaseID()
	f.pass()
	if status, _ := f.wait(next); status != "armed" {
		t.Fatalf("the next wait is %s", status)
	}
}

// A chat whose deadline passes while the store refuses goes on once the store answers.
func TestAChatsDeadlineArrivesAfterTheStoreRefusedIt(t *testing.T) {
	f := newEndingFixture(t, false)
	leaseID := f.armWait(time.Now().Add(time.Hour))
	f.refused(func() {
		f.loop.Waits.EnterSleep(t.Context(), endingSession, time.Now(), "wait", []loopwake.WaitTrigger{loopwake.WaitTriggerTimer}, nil, loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)
		testutil.WaitFor(t, "the deadline to fire", func() bool { return f.visible.Load() == 0 })
		f.join()
	})
	f.pass()
	f.pass()
	if status, _ := f.wait(leaseID); status != "timed_out" || len(f.resumed) != 1 || f.resumed[0].LeaseID != leaseID {
		t.Fatalf("the wait is %s and the chat resumed with %+v", status, f.resumed)
	}
}

// A wait that a turn took over no longer holds the chat, so a worker that
// finishes then still wakes it while the store cannot close that wait.
func TestAFinishedWorkerWakesAChatWhoseWaitWasTakenOver(t *testing.T) {
	f := newEndingFixture(t, false)
	turns, run := 0, &wokenHost{f: f, asked: map[string]bool{}}
	f.host = func(deps *loopwake.LoopDeps) {
		deps.WorkflowSource = &loopwake.WorkflowDomains{Runs: run, Approvals: run, Obligations: run}
		deps.RunPrompt = func(_ context.Context, wake loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			if wake.CompletingJobID == "job-1" {
				turns++
				f.owed = nil
			}
			return &promptresult.Result{}, nil
		}
	}
	f.start()
	f.armWait(time.Time{})
	f.refused(func() {
		f.loop.Waits.InterruptSleep(t.Context(), endingSession)
		f.finish(anchor.WorkerTaskFinished, "job-1")
		f.join()
	})
	f.pass()
	f.pass()
	if turns != 1 {
		t.Fatalf("the finished worker woke the chat %d times", turns)
	}
}

// A wait on any command ends at the restart that ended the commands, with the
// one that ended while the session waited if there was one.
func TestAWaitOnAnyCommandEndsWhenARestartLeftNone(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ended   bool
		unread  int
		outcome awaitstore.Outcome
	}{
		{"none ended", false, 0, awaitstore.OutcomeUnavailable},
		{"one ended", true, 0, awaitstore.OutcomeSatisfied},
		{"one ended and was unread at first", true, 1, awaitstore.OutcomeSatisfied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forChatAndWorker(t, func(t *testing.T, f *endingFixture) {
				armed, err := f.waits.Arm(t.Context(), f.lease(awaitstore.Condition{Kind: "process_done"}))
				testutil.FailErr(t, "arm the wait", err)
				f.parkJob()
				f.commandDone = true
				reads := 0
				f.host = func(deps *loopwake.LoopDeps) {
					deps.ProcessEndedSince = func(_ context.Context, _ string, since time.Time) (string, string, bool, error) {
						if reads++; reads <= tc.unread {
							return "", "", false, errors.New("the commands cannot be read")
						}
						if since.IsZero() || since.After(time.Now()) {
							t.Errorf("asked for what ended since %v", since)
						}
						return "command-1", endingResult, tc.ended, nil
					}
				}
				f.start()
				testutil.FailErr(t, "recover the waits", loopwake.RecoverWaitLeases(t.Context(), f.loop.Subscriptions, f.waits))
				f.pass()
				f.pass()
				winner := f.continues(armed.ID)
				if winner.Outcome != tc.outcome || tc.ended && (winner.Report != endingResult || len(winner.Handles) != 1 || winner.Handles[0] != "command-1") {
					t.Fatalf("the wait ended with %+v", winner)
				}
			})
		})
	}
}

// One wait that cannot be closed at the start of the engine does not keep the others from it.
func TestARecoveryTheStoreRefusedIsFinishedByThePass(t *testing.T) {
	forChatAndWorker(t, func(t *testing.T, f *endingFixture) {
		leaseID := f.park().LeaseID()
		f.start()
		f.loop.Subscriptions.SetLostProgramResult(func(context.Context, string, string, json.RawMessage) (tools.ProgramReceipt, error) {
			return tools.ProgramReceipt{State: api.CommandProgramStateCompleted, Result: endingResult}, nil
		})
		f.refused(func() {
			testutil.FailErr(t, "recover the waits", loopwake.RecoverWaitLeases(t.Context(), f.loop.Subscriptions, f.waits))
		})
		f.pass()
		if winner := f.continues(leaseID); winner.Outcome != awaitstore.OutcomeCompleted || winner.Report != endingResult || f.stops != 0 {
			t.Fatalf("after %d stops the lost command ended with %+v", f.stops, winner)
		}
	})
}

// Receipts that cannot be read are asked for again, and only a pass ends the wait
// without them. A command completed or was interrupted only if they say so.
func TestALostCommandEndsAsItsReceiptsSay(t *testing.T) {
	outcomes := map[api.CommandProgramState]awaitstore.Outcome{
		api.CommandProgramStateCompleted: awaitstore.OutcomeCompleted, api.CommandProgramStateFailed: awaitstore.OutcomeCompleted,
		api.CommandProgramStateRejected: awaitstore.OutcomeCompleted, api.CommandProgramStateInterrupted: awaitstore.OutcomeInterrupted,
		api.CommandProgramStateRunning: awaitstore.OutcomeUnavailable, api.CommandProgramStateWaiting: awaitstore.OutcomeUnavailable,
	}
	for _, state := range api.AllCommandProgramStateValues() {
		outcome, ok := outcomes[state]
		if !ok {
			t.Fatalf("how a lost command in state %q ends has no case here", state)
		}
		// The restart reads, then what happens elsewhere, then the first pass.
		for unread := range 4 {
			for _, published := range []bool{true, false} {
				if !published && state != api.CommandProgramStateCompleted {
					continue
				}
				t.Run(fmt.Sprintf("%s/unread=%d/published=%t", state, unread, published), func(t *testing.T) {
					forChatAndWorker(t, func(t *testing.T, f *endingFixture) {
						leaseID := f.park().LeaseID()
						f.start()
						receipt := tools.ProgramReceipt{State: state}
						if published {
							receipt.Result = endingResult
						}
						reads := 0
						f.loop.Subscriptions.SetLostProgramResult(func(context.Context, string, string, json.RawMessage) (tools.ProgramReceipt, error) {
							if reads++; reads <= unread {
								return tools.ProgramReceipt{}, errors.New("the receipts cannot be read")
							}
							return receipt, nil
						})
						testutil.FailErr(t, "recover the waits", loopwake.RecoverWaitLeases(t.Context(), f.loop.Subscriptions, f.waits))
						// What ends for another session only asks sooner; it is no pass.
						f.loop.Waits.InterruptSleep(t.Context(), "another-session")
						f.join()
						if status, _ := f.wait(leaseID); (status == "armed") != (unread > 1) {
							t.Fatalf("with %d failing reads the wait is %s before the pass", unread, status)
						}
						f.pass()
						f.pass()
						want, code := outcome, ""
						if unread == 3 {
							want = awaitstore.OutcomeUnavailable
						}
						if want == awaitstore.OutcomeInterrupted {
							code = policycode.ToolOwnerInterrupted.String()
						}
						// Without a known end, what the receipts hold is no result, and the
						// report says what to check.
						report := endingResult
						if want == awaitstore.OutcomeUnavailable || !published {
							var err error
							report, err = guidance.RenderGuidance(t.Context(), "utility/command-result-missing", map[string]any{"completed": want == awaitstore.OutcomeCompleted})
							testutil.FailErr(t, "render the notice", err)
						}
						winner := f.continues(leaseID)
						if winner.Outcome != want || winner.Code != code || winner.Report != report {
							t.Fatalf("after %d failed reads the lost command ended with %+v", unread, winner)
						}
						if reads != min(unread+1, 3) || f.stops != 0 {
							t.Fatalf("the receipts were read %d times and the command stopped %d times", reads, f.stops)
						}
					})
				})
			}
		}
	}
}

// passedQueue says when a pass has asked for all that is over.
type passedQueue struct {
	*worker.SQLQueue
	passed chan struct{}
}

func (q passedQueue) ResumeReadyWaits(ctx context.Context) (int, error) {
	defer func() { q.passed <- struct{}{} }()
	return q.SQLQueue.ResumeReadyWaits(ctx)
}

// A pass that finds no work asks the store as often as its loop declares: an
// idle engine is judged by that number.
func TestAnIdlePassAsksWhatItsLoopDeclares(t *testing.T) {
	const loop = "worker.LocalWorkerPoller.askAgain"
	f := newEndingFixture(t, false)
	queue := passedQueue{SQLQueue: f.queue, passed: make(chan struct{}, 1)}
	poller := worker.NewLocalWorkerPoller(queue, f.tasks, struct{ worker.WorkerExecutor }{}, worker.DefaultWorkersConfig(), struct{ worker.OutcomeRecorder }{})
	poller.MaintenanceInterval = time.Hour
	asked := func() int64 { return workcount.Snapshot()["store_statements_by_loop"][loop] }
	before := asked()

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	ended := make(chan error, 1)
	go func() { ended <- poller.Run(ctx) }()
	select {
	case <-queue.passed:
	case err := <-ended:
		t.Fatalf("the poller ended before its first pass: %v", err)
	}
	got := asked() - before
	stop()
	<-ended
	if _, _, declared := workcount.PeriodicGauges(); got == 0 || got != declared[loop] {
		t.Fatalf("an idle pass asked %d times, its loop declares %d", got, declared[loop])
	}
}
