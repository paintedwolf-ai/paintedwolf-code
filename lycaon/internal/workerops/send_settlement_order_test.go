package workerops_test

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func newOrderedFixture(t *testing.T) (*db.Store, worker.SQLServices, *workerrecords.Store, *workerops.Service, workerrecords.Actor, workerrecords.Actor, string) {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "send_settlement.db")
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	ts := timelayout.Format(time.Now().UTC())
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'repo-researcher', ?, ?, ?, 'coord', NULL)`,
		testdbseed.DefaultProjectID, ts, ts, ts)
	testutil.FailErr(t, "insert child", err)

	services := worker.NewSQLServices(sqlDB, 4)
	q := services.Queue
	records := workerrecords.New(sqlDB)
	worker.SetSettlementContinuation(q, records, nil)

	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	child := workerrecords.Actor{SessionID: "child", Role: workerrecords.RoleWorker, PrincipalID: "child"}
	w, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "surveyor", AgentType: "repo-researcher", ScopeMode: "read", ChildSessionID: "child",
		Charter: api.WorkerTaskCharter{Goal: "initial brief"},
	})
	testutil.FailErr(t, "create worker", err)

	svc := &workerops.Service{
		Reader:     workerops.Reader{Records: records, Jobs: services.Tasks, Decisions: decisions{}},
		WakeParked: func(context.Context, string) error { return nil },
		Release:    func(context.Context, string) error { return nil },
		Agents:     func(string) (bool, bool) { return false, true },
	}
	return sqlDB, services, records, svc, coord, child, w.WorkerID
}

// Invariant I17: across deterministic and concurrent interleavings of a send
// (Service.Instruct) and a settlement (SQLQueue.Complete) on one worker,
// an instruction committed first is counted by the settlement, one committed
// after goes to the round the settlement admitted or starts one, and the
// send receipt's round always equals the stored message's round.
func TestSendAndSettlementOrderingInvariant(t *testing.T) {
	for _, legStatus := range []string{"complete", "partial"} {
		for iter := range 12 {
			t.Run(fmt.Sprintf("%s-iter-%d", legStatus, iter), func(t *testing.T) {
				_, services, records, svc, coord, child, workerID := newOrderedFixture(t)
				q := services.Queue

				_, err := q.Enqueue(t.Context(), api.WorkerTask{
					ID: "job-1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
					AgentType: "repo-researcher", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
					Prompt: "work", Brief: "initial brief", ExecutionTarget: api.ExecutionTargetLocal,
				})
				testutil.FailErr(t, "enqueue job-1", err)
				_, err = records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "admit-1"}, workerID, workerrecords.RoundSpec{
					JobID: "job-1", ExecutionTarget: "local",
				})
				testutil.FailErr(t, "admit round 1", err)
				claimed, err := q.ClaimNext(t.Context(), worker.ClaimRequest{
					ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal,
				})
				testutil.FailErr(t, "claim job-1", err)

				enqueuer := func(ctx context.Context, rj workerops.RoundJob, admit workerops.RoundAdmitter) (workerrecords.RoundReceipt, error) {
					jobID := fmt.Sprintf("job-started-%d", iter)
					var rec workerrecords.RoundReceipt
					_, err := q.EnqueueWithRound(ctx, api.WorkerTask{
						ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
						AgentType: "repo-researcher", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
						Prompt: rj.Instructions, Brief: rj.Worker.Charter.Goal, ExecutionTarget: api.ExecutionTargetLocal,
					}, func(admitCtx context.Context, tx *sql.Tx, id, target string) error {
						var aErr error
						rec, aErr = admit(admitCtx, tx, id, target)
						return aErr
					})
					return rec, err
				}

				res := api.WorkerResult{
					Status:           string(api.WorkerSummaryStatusComplete),
					Provenance:       api.WorkerResultProvenanceCompleteLeg,
					CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatus(legStatus), Brief: "done"},
				}

				var (
					receipt   workerops.Receipt
					sendErr   error
					committed bool
					compErr   error
				)
				switch iter % 3 {
				case 0:
					// Send before settlement.
					receipt, sendErr = svc.Instruct(t.Context(), coord, workerrecords.Op{ID: "inst"}, workerops.Instruction{
						Worker: "surveyor", Instructions: "check edge case", Goal: "updated brief",
						RoundCheck: workerops.RoundCheckExact, ExpectedRound: 1,
					}, enqueuer)
					committed, compErr = q.Complete(t.Context(), claimed, res)
				case 1:
					// Settlement before send.
					committed, compErr = q.Complete(t.Context(), claimed, res)
					receipt, sendErr = svc.Instruct(t.Context(), coord, workerrecords.Op{ID: "inst"}, workerops.Instruction{
						Worker: "surveyor", Instructions: "check edge case", Goal: "updated brief",
						RoundCheck: workerops.RoundCheckExact, ExpectedRound: 1,
					}, enqueuer)
				default:
					// Concurrent race between send and settlement.
					start := make(chan struct{})
					var wg sync.WaitGroup
					wg.Add(2)
					go func() {
						defer wg.Done()
						<-start
						receipt, sendErr = svc.Instruct(t.Context(), coord, workerrecords.Op{ID: "inst"}, workerops.Instruction{
							Worker: "surveyor", Instructions: "check edge case", Goal: "updated brief",
							RoundCheck: workerops.RoundCheckExact, ExpectedRound: 1,
						}, enqueuer)
					}()
					go func() {
						defer wg.Done()
						<-start
						committed, compErr = q.Complete(t.Context(), claimed, res)
					}()
					close(start)
					wg.Wait()
				}

				testutil.FailErr(t, "send", sendErr)
				testutil.FailErr(t, "complete", compErr)
				if !committed {
					t.Fatal("completion did not commit")
				}

				// Verify the stored message's round equals receipt.Round (I17).
				msgs, err := records.Messages.History(t.Context(), coord, workerID, 0, 10)
				testutil.FailErr(t, "history", err)
				if len(msgs) != 1 {
					t.Fatalf("messages = %+v, want 1", msgs)
				}
				stored := msgs[0]
				if receipt.Round != stored.RoundOrdinal || receipt.InstructionSeq != stored.Seq {
					t.Fatalf("I17 violated: receipt (round=%d seq=%d) != stored (round=%d seq=%d)", receipt.Round, receipt.InstructionSeq, stored.RoundOrdinal, stored.Seq)
				}

				// A round 2 must exist and be unsettled, and the instruction must
				// be either in round 2's opening set or outstanding for round 2.
				rounds, err := records.Rounds(t.Context(), coord, workerID)
				testutil.FailErr(t, "rounds", err)
				if len(rounds) != 2 || rounds[1].SettledAt != "" {
					t.Fatalf("rounds = %+v, want active round 2", rounds)
				}
				if receipt.Round == 1 {
					// Committed before settlement -> counted by settlement -> in round 2's opening set!
					if rounds[0].NextRound != 2 {
						t.Fatalf("send committed in round 1 but round 1 NextRound=%d, want 2", rounds[0].NextRound)
					}
					frame, ok, err := records.RoundFrame(t.Context(), child)
					testutil.FailErr(t, "round 2 frame", err)
					if !ok || len(frame.Instructions) != 1 || frame.Instructions[0].Seq != stored.Seq {
						t.Fatalf("round 2 opening = %+v, want seq %d", frame.Instructions, stored.Seq)
					}
				} else if receipt.Round != 2 {
					t.Fatalf("unexpected receipt round %d", receipt.Round)
				}
				// Standing brief updated atomically in all orderings.
				w, err := records.Worker(t.Context(), coord, workerID)
				testutil.FailErr(t, "worker", err)
				if w.Charter.Goal != "updated brief" {
					t.Fatalf("worker goal = %q, want %q", w.Charter.Goal, "updated brief")
				}
			})
		}
	}
}

type settlingOnSecondRead struct {
	workerops.Jobs
	mu     sync.Mutex
	calls  int
	settle func()
}

func (r *settlingOnSecondRead) ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error) {
	t, ok, err := r.Jobs.ReadTask(ctx, jobID)
	r.mu.Lock()
	r.calls++
	fire := r.calls == 2
	r.mu.Unlock()
	if fire {
		r.settle()
	}
	return t, ok, err
}

// Invariant I17 (exact interleaving): when settlement commits between
// Instruct's state read and AppendMessage, Instruct observes ErrNoRunningRound,
// re-reads settled state, and starts round 2 with the receipt naming round 2.
func TestInstructStartsRoundWhenSettlementCommitsBeforeAppend(t *testing.T) {
	_, services, records, svc, coord, _, workerID := newOrderedFixture(t)
	q := services.Queue

	_, err := q.Enqueue(t.Context(), api.WorkerTask{
		ID: "job-1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "repo-researcher", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		Prompt: "work", Brief: "initial brief", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue job-1", err)
	_, err = records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "admit-1"}, workerID, workerrecords.RoundSpec{
		JobID: "job-1", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 1", err)
	claimed, err := q.ClaimNext(t.Context(), worker.ClaimRequest{
		ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim job-1", err)

	var completeErr error
	svc.Reader.Jobs = &settlingOnSecondRead{
		Jobs: services.Tasks,
		settle: func() {
			_, completeErr = q.Complete(t.Context(), claimed, api.WorkerResult{
				Status:           string(api.WorkerSummaryStatusComplete),
				Provenance:       api.WorkerResultProvenanceCompleteLeg,
				CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete", Brief: "done"},
			})
		},
	}

	enqueuer := func(ctx context.Context, rj workerops.RoundJob, admit workerops.RoundAdmitter) (workerrecords.RoundReceipt, error) {
		var rec workerrecords.RoundReceipt
		_, err := q.EnqueueWithRound(ctx, api.WorkerTask{
			ID: "job-2", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
			AgentType: "repo-researcher", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
			Prompt: rj.Instructions, Brief: rj.Worker.Charter.Goal, ExecutionTarget: api.ExecutionTargetLocal,
		}, func(admitCtx context.Context, tx *sql.Tx, id, target string) error {
			var aErr error
			rec, aErr = admit(admitCtx, tx, id, target)
			return aErr
		})
		return rec, err
	}

	receipt, err := svc.Instruct(t.Context(), coord, workerrecords.Op{ID: "inst-race"}, workerops.Instruction{
		Worker: "surveyor", Instructions: "check fallback", Goal: "updated brief",
		RoundCheck: workerops.RoundCheckExact, ExpectedRound: 1,
	}, enqueuer)
	testutil.FailErr(t, "complete during resolve", completeErr)
	testutil.FailErr(t, "instruct after mid-call settle", err)
	if receipt.Outcome != api.WorkerInstructOutcomeStarted || receipt.Round != 2 || receipt.JobID != "job-2" {
		t.Fatalf("receipt = %+v, want started round 2 job-2", receipt)
	}
	msgs, err := records.Messages.History(t.Context(), coord, workerID, 0, 10)
	testutil.FailErr(t, "history", err)
	if len(msgs) != 1 || msgs[0].RoundOrdinal != 2 || msgs[0].Seq != receipt.InstructionSeq {
		t.Fatalf("stored messages = %+v, want round 2 seq %d", msgs, receipt.InstructionSeq)
	}
}
