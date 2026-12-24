package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	endingSession = "waiting-session"
	endingJob     = "waiting-job"
	endingResult  = `{"program_id":"program-1","state":"completed","stdout":"done\n"}`
)

// endingFixture is one session, a chat's or a worker's, whose waits the engine's pass asks for.
type endingFixture struct {
	t        *testing.T
	worker   bool
	database *db.Store
	waits    *awaitstore.Store
	records  *workerrecords.Store
	workerID string
	queue    *worker.SQLQueue
	loop     *loopwake.LoopEngine
	resumed  []loopwake.WaitDelivery
	stops    int
	// stopping holds a command's stop open, if set.
	stopping chan struct{}
	// chat is what the session's transcript holds, by message ID; chatErr is
	// why it cannot be read.
	chat    map[string]string
	chatErr error
	// published counts the openings and ends of the session's visible waits.
	published atomic.Int32
}

func newEndingFixture(t *testing.T, ofWorker bool) *endingFixture {
	t.Helper()
	database := testdbfixture.Open(t, "store.db")
	f := &endingFixture{t: t, worker: ofWorker, database: database, waits: &awaitstore.Store{DB: database}, records: workerrecords.New(database), chat: map[string]string{}}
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
	f.queue = workertest.OnDatabase(f.t, f.database, 1)
	f.loop = loopwake.NewLoopEngine()
	f.loop.Subscriptions.SetWaitStore(f.waits)
	f.loop.SetDeps(loopwake.LoopDeps{
		IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
		Limits:               func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		ParentWorkerReading: func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{Known: true}, nil
		},
		GetSession: func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: endingSession, Status: api.SessionStatusIdle}, nil
		},
		HasMessage: func(_ context.Context, _, messageID string) (bool, error) {
			_, has := f.chat[messageID]
			return has, f.chatErr
		},
		PublishWaitLease: func(context.Context, string, loopwake.WaitLease) { f.published.Add(1) },
		RunWaitResume: func(_ context.Context, _ string, delivery loopwake.WaitDelivery) (*promptresult.Result, error) {
			f.resumed = append(f.resumed, delivery)
			f.chat[delivery.LeaseID] = delivery.Condition.Report
			return &promptresult.Result{}, delivery.Admitted()
		},
	})
	loop := f.loop
	f.t.Cleanup(func() { loop.ForgetSession(context.Background(), endingSession) })
	f.queue.SetWaitLoop(loop.Subscriptions)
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
			Interrupt: func(context.Context) string {
				f.stops++
				if f.stopping != nil {
					<-f.stopping
				}
				return endingResult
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

func (f *endingFixture) instruct() {
	f.t.Helper()
	_, err := f.records.AppendMessage(f.t.Context(), coordinatorActor, workerrecords.Op{ID: "instruct"}, f.workerID, workerrecords.MessageSpec{Body: "the server is up now"})
	testutil.FailErr(f.t, "store the instruction", err)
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
		return nil
	})
}

func (f *endingFixture) armWait(deadline time.Time) string {
	f.t.Helper()
	lease := awaitstore.Lease{
		SessionID: endingSession, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call", ProfileID: "implementer", Deadline: deadline,
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"command-1"}}},
	}
	if f.worker {
		lease.WorkerJobID = endingJob
	}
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
	job, found, err := f.queue.ReadTask(f.t.Context(), endingJob)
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
		f.refused(func() { parked.Settle(t.Context(), endingResult, nil) })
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
		if winner := f.continues(parked.LeaseID()); winner.Outcome != awaitstore.OutcomeRefused || winner.Handle != "job-1" || started != 1 {
			t.Fatalf("after %d starts the command went on as %+v", started, winner)
		}
	})
}

// An instruction that nobody announces again still reaches a worker that waits.
func TestAnInstructionArrivesAfterTheStoreRefusedToWakeItsWorker(t *testing.T) {
	for _, program := range []bool{false, true} {
		for _, instructedFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("command=%t/instructed first=%t", program, instructedFirst), func(t *testing.T) {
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
				f.refused(func() {
					_, _ = f.queue.ResumeReadyWaits(t.Context())
					f.join()
				})
				f.pass()
				f.pass()
				winner := f.continues(leaseID)
				if program && (winner.Outcome != awaitstore.OutcomeInterrupted || winner.Report != endingResult || f.stops != 1) {
					t.Fatalf("after %d stops the command ended with %+v", f.stops, winner)
				}
				if !program && winner.Kind != "instruction" {
					t.Fatalf("the wait ended with %+v", winner)
				}
			})
		}
	}
}

func TestAReadInstructionLeavesItsWorkerWaiting(t *testing.T) {
	f := newEndingFixture(t, true)
	f.instruct()
	reader := workerrecords.Actor{SessionID: endingSession, Role: workerrecords.RoleWorker, PrincipalID: endingSession}
	page, err := f.records.OpenPageBounded(t.Context(), reader, f.workerID, 0, 1, 0)
	testutil.FailErr(t, "open the page", err)
	testutil.FailErr(t, "commit the page", f.records.CommitPage(t.Context(), reader, f.workerID, 0, page.ID))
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
	if status, winner := f.wait(leaseID); status != "resolved" || winner.Report != endingResult || f.stops != 1 {
		t.Fatalf("after %d stops the wait is %s with %+v", f.stops, status, winner)
	}
}

// The turn that takes over a wait has its result at once; the wait is closed when the store allows it.
func TestAnInterruptedWaitIsClosedAfterTheStoreRefusedIt(t *testing.T) {
	for _, ended := range []bool{false, true} {
		t.Run(fmt.Sprintf("ended before=%t", ended), func(t *testing.T) {
			forChatAndWorker(t, func(t *testing.T, f *endingFixture) {
				parked := f.park()
				f.refused(func() {
					if ended {
						parked.Settle(t.Context(), endingResult, nil)
					}
					f.loop.Waits.InterruptSleep(t.Context(), endingSession)
				})
				if err := f.openTurn(errors.New("the chat refused it")); err == nil {
					t.Fatal("the turn opened without the result")
				}
				testutil.FailErr(t, "open the turn", f.openTurn(nil))
				if f.chat[parked.LeaseID()] != endingResult {
					t.Fatalf("the chat has %v", f.chat)
				}
				f.pass()
				if status, winner := f.wait(parked.LeaseID()); status != "interrupted" || winner.Report != endingResult {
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
		testutil.WaitFor(t, "the deadline to fire", func() bool { return f.published.Load() == 2 })
		f.join()
	})
	f.pass()
	f.pass()
	if status, _ := f.wait(leaseID); status != "timed_out" || len(f.resumed) != 1 || f.resumed[0].LeaseID != leaseID {
		t.Fatalf("the wait is %s and the chat resumed with %+v", status, f.resumed)
	}
}

// One wait that cannot be closed at the start of the engine does not keep the others from it.
func TestARecoveryTheStoreRefusedIsFinishedByThePass(t *testing.T) {
	forChatAndWorker(t, func(t *testing.T, f *endingFixture) {
		leaseID := f.park().LeaseID()
		f.start()
		f.loop.Subscriptions.SetLostProgramResult(func(context.Context, string, string) (string, error) { return endingResult, nil })
		f.refused(func() {
			testutil.FailErr(t, "recover the waits", loopwake.RecoverWaitLeases(t.Context(), f.loop.Subscriptions, f.waits))
		})
		f.pass()
		if winner := f.continues(leaseID); winner.Outcome != awaitstore.OutcomeInterrupted || !strings.Contains(winner.Report, "done") || f.stops != 0 {
			t.Fatalf("after %d stops the lost command ended with %+v", f.stops, winner)
		}
	})
}
