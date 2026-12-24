package loopwake

import (
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

const parkedWorkerJob = "parked-job"

// parkedWorkerFixture is one worker round whose session parks its calls.
type parkedWorkerFixture struct {
	*parkFixture
	records  *workerrecords.Store
	coord    workerrecords.Actor
	workerID string
}

func newParkedWorkerFixture(t *testing.T) *parkedWorkerFixture {
	t.Helper()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
	const at = "2026-11-14T00:00:00Z"
	_, err := database.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, parkSession, testdbseed.DefaultProjectID, at, at, at)
	testutil.FailErr(t, "insert worker session", err)
	_, err = database.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES (?, ?, 'coord', ?, 'implementer', 'running', 'p', 'b', ?)`, parkedWorkerJob, testdbseed.DefaultProjectID, parkSession, at)
	testutil.FailErr(t, "insert worker job", err)
	f := &parkedWorkerFixture{
		parkFixture: newParkFixtureOn(t, database), records: workerrecords.New(database),
		coord: workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"},
	}
	f.workerJobID = parkedWorkerJob
	w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "builder", AgentType: "implementer", ScopeMode: "write", ChildSessionID: parkSession})
	testutil.FailErr(t, "create worker", err)
	f.workerID = w.WorkerID
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit"}, f.workerID, workerrecords.RoundSpec{JobID: parkedWorkerJob, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)
	return f
}

func (f *parkedWorkerFixture) instruct(t *testing.T) {
	t.Helper()
	_, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "instruct"}, f.workerID, workerrecords.MessageSpec{Body: "the server is up now"})
	testutil.FailErr(t, "store instruction", err)
}

func (f *parkedWorkerFixture) jobStatus(t *testing.T, status api.WorkerStatus) {
	t.Helper()
	_, err := f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET status = ? WHERE id = ?`, string(status), parkedWorkerJob)
	testutil.FailErr(t, "set job status", err)
}

func (f *parkedWorkerFixture) wake(t *testing.T) bool {
	t.Helper()
	woken, err := f.loop.Subscriptions.WakeParkedWorker(t.Context(), parkedWorkerJob)
	testutil.FailErr(t, "wake parked worker", err)
	return woken
}

func (f *parkedWorkerFixture) armWait(t *testing.T) string {
	t.Helper()
	lease, err := f.store.Arm(t.Context(), awaitstore.Lease{
		SessionID: parkSession, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "wait-call", ProfileID: "implement",
		WorkerJobID: parkedWorkerJob, Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"command-1"}}},
	})
	testutil.FailErr(t, "arm worker wait", err)
	return lease.ID
}

// A worker never stays parked on an instruction it has not been shown,
// whichever of the two is stored first, and the job wakes only once parked.
func TestUnreadInstructionEndsAParkedWorkersWait(t *testing.T) {
	const partial = `{"program_id":"program-1","state":"interrupted","stdout":"start\n"}`
	for _, program := range []bool{false, true} {
		for _, instructionFirst := range []bool{false, true} {
			name := "wait"
			if program {
				name = "program"
			}
			if instructionFirst {
				name += "/instruction then park"
			} else {
				name += "/park then instruction"
			}
			t.Run(name, func(t *testing.T) {
				f := newParkedWorkerFixture(t)
				var call *parkedCall
				var leaseID string
				if program {
					call = f.park(t, "program-1", partial)
					leaseID = call.parked.LeaseID()
				} else {
					leaseID = f.armWait(t)
				}
				first, second := func() { f.jobStatus(t, api.WorkerStatusWaiting) }, func() { f.instruct(t) }
				if instructionFirst {
					first, second = second, first
				}
				first()
				if f.wake(t) {
					t.Fatal("woken before the worker was parked with an unread instruction")
				}
				second()
				if !f.wake(t) {
					t.Fatal("the worker stays parked on an unread instruction")
				}
				resumed, winner, ok, err := f.store.PendingWorkerResume(t.Context(), parkedWorkerJob)
				testutil.FailErr(t, "read worker resume", err)
				if !ok || resumed != leaseID {
					t.Fatalf("resume %q ok=%v, want lease %q", resumed, ok, leaseID)
				}
				if !program {
					if winner.Kind != "instruction" || winner.Outcome != "received" {
						t.Fatalf("winner %+v", winner)
					}
					return
				}
				if winner.Kind != "program_done" || winner.Outcome != awaitstore.OutcomeInterrupted || winner.Report != partial {
					t.Fatalf("the resume lost the program's result: %+v", winner)
				}
				<-call.interrupted
				call.parked.Settle(t.Context(), "late result", nil)
				if status, late := f.lease(t, leaseID); status != "resolved" || late.Report != partial {
					t.Fatalf("the program's late end rewrote its interruption: %s %+v", status, late)
				}
				f.park(t, "program-2", "")
			})
		}
	}
}

// A wake the store could not record is reported, and the next one still ends
// the wait with what the program had produced.
func TestWakeSurvivesAStoreThatRefusedIt(t *testing.T) {
	const partial = `{"program_id":"program-1","state":"interrupted","stdout":"start\n"}`
	f := newParkedWorkerFixture(t)
	leaseID := f.park(t, "program-1", partial).parked.LeaseID()
	f.jobStatus(t, api.WorkerStatusWaiting)
	f.instruct(t)
	_, err := f.database.ExecContext(t.Context(), `CREATE TRIGGER refuse BEFORE UPDATE ON wait_leases BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	testutil.FailErr(t, "refuse lease writes", err)
	if woken, err := f.loop.Subscriptions.WakeParkedWorker(t.Context(), parkedWorkerJob); woken || err == nil {
		t.Fatalf("refused wake reported woken=%v err=%v", woken, err)
	}
	_, err = f.database.ExecContext(t.Context(), `DROP TRIGGER refuse`)
	testutil.FailErr(t, "accept lease writes", err)
	if !f.wake(t) {
		t.Fatal("the worker stays parked after its wake was refused once")
	}
	if status, winner := f.lease(t, leaseID); status != "resolved" || winner.Report != partial {
		t.Fatalf("lease %s %+v", status, winner)
	}
}

func TestReadInstructionLeavesTheWorkerParked(t *testing.T) {
	f := newParkedWorkerFixture(t)
	f.instruct(t)
	worker := workerrecords.Actor{SessionID: parkSession, Role: workerrecords.RoleWorker, PrincipalID: parkSession}
	page, err := f.records.Messages.ListOutstanding(t.Context(), worker, f.workerID, workerrecords.OutstandingOptions{})
	testutil.FailErr(t, "list unread instructions", err)
	if len(page.Messages) != 1 {
		t.Fatalf("unread = %+v", page.Messages)
	}
	_, err = f.records.Messages.RecordReads(t.Context(), worker, []workerrecords.MessageRef{{WorkerID: f.workerID, Seq: page.Messages[0].Seq}}, workerrecords.ReadSourcePresented, "request-1")
	testutil.FailErr(t, "record read", err)
	leaseID := f.armWait(t)
	f.jobStatus(t, api.WorkerStatusWaiting)
	if f.wake(t) {
		t.Fatal("a worker was woken for an instruction it has read")
	}
	if status, _ := f.lease(t, leaseID); status != "armed" {
		t.Fatalf("lease %s", status)
	}
}

// A host that stopped between storing an instruction and waking the worker
// wakes it at the next start.
func TestRecoveryWakesAWorkerParkedOnAnUnreadInstruction(t *testing.T) {
	f := newParkedWorkerFixture(t)
	leaseID := f.armWait(t)
	f.jobStatus(t, api.WorkerStatusWaiting)
	f.instruct(t)
	after := newParkFixtureOn(t, f.database)
	testutil.FailErr(t, "recover wait leases", RecoverWaitLeases(t.Context(), after.loop.Subscriptions, after.store))
	if status, winner := f.lease(t, leaseID); status != "resolved" || winner.Kind != "instruction" {
		t.Fatalf("recovered lease %s %+v", status, winner)
	}
}
