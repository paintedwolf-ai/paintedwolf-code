package workerops_test

import (
	"context"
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
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type liveJobReader struct {
	store *worker.SQLStore
}

func (r liveJobReader) Get(id string) (*api.WorkerTask, bool) {
	t, err := r.store.Get(context.Background(), id)
	if err != nil || t == nil {
		return nil, false
	}
	return t, true
}

func newOrderedFixture(t *testing.T) (*db.Store, *worker.SQLStore, *workerrecords.Store, *workerops.Service, workerrecords.Actor, workerrecords.Actor, string) {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "send_settlement.db")
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	ts := timelayout.Format(time.Now().UTC())
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'repo-researcher', ?, ?, ?, 'coord', NULL)`,
		testdbseed.DefaultProjectID, ts, ts, ts)
	testutil.FailErr(t, "insert child", err)

	sqlSvc := worker.NewSQLServices(sqlDB, 4)
	records := workerrecords.New(sqlDB)
	sqlSvc.Store.SetWorkerRecords(records)

	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	child := workerrecords.Actor{SessionID: "child", Role: workerrecords.RoleWorker, PrincipalID: "child"}
	w, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "surveyor", AgentType: "repo-researcher", ScopeMode: "read", ChildSessionID: "child",
	})
	testutil.FailErr(t, "create worker", err)

	svc := &workerops.Service{
		Reader:     workerops.Reader{Records: records, Jobs: liveJobReader{store: sqlSvc.Store}, Decisions: decisions{}},
		WakeParked: func(context.Context, string) error { return nil },
		Release:    func(context.Context, string) error { return nil },
		Agents:     func(string) (bool, bool) { return false, true },
	}
	return sqlDB, sqlSvc.Store, records, svc, coord, child, w.WorkerID
}

// Invariant I17: across deterministic and concurrent interleavings of a send
// (Service.Instruct) and a settlement (SQLStore.CompleteJob) on one worker,
// an instruction committed first is counted by the settlement, one committed
// after goes to the round the settlement admitted or starts one, and the
// send receipt's round always equals the stored message's round.
func TestSendAndSettlementOrderingInvariant(t *testing.T) {
	for _, legStatus := range []string{"complete", "partial"} {
		for iter := range 12 {
			t.Run(fmt.Sprintf("%s-iter-%d", legStatus, iter), func(t *testing.T) {
				_, store, records, svc, coord, child, workerID := newOrderedFixture(t)

				_, err := store.Enqueue(t.Context(), api.WorkerTask{
					ID: "job-1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
					AgentType: "repo-researcher", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
					Prompt: "work", Brief: "initial brief", ExecutionTarget: api.ExecutionTargetLocal,
				})
				testutil.FailErr(t, "enqueue job-1", err)
				_, err = records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "admit-1"}, workerID, workerrecords.RoundSpec{
					JobID: "job-1", ExecutionTarget: "local",
				})
				testutil.FailErr(t, "admit round 1", err)
				claimed, err := store.ClaimNext(t.Context(), worker.ClaimRequest{
					ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal,
				})
				testutil.FailErr(t, "claim job-1", err)

				enqueuer := func(ctx context.Context, rj workerops.RoundJob) (string, string, error) {
					jobID := fmt.Sprintf("job-started-%d", iter)
					_, err := store.Enqueue(ctx, api.WorkerTask{
						ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
						AgentType: "repo-researcher", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
						Prompt: rj.Instructions, Brief: rj.Worker.Charter.Goal, ExecutionTarget: api.ExecutionTargetLocal,
					})
					return jobID, "local", err
				}

				res := api.WorkerResult{
					Status:           string(api.WorkerSummaryStatusComplete),
					Provenance:       workerstate.ResultProvenanceCompleteLeg,
					CompletionReport: &api.WorkerCompletionReport{LegStatus: legStatus, Brief: "done"},
				}

				var (
					receipt workerops.Receipt
					sendErr error
					comp    worker.JobCompletion
					compErr error
				)
				switch iter % 3 {
				case 0:
					// Send before settlement.
					receipt, sendErr = svc.Instruct(t.Context(), coord, workerrecords.Op{ID: "inst"}, workerops.Instruction{
						Worker: "surveyor", Instructions: "check edge case", Goal: "updated brief",
					}, enqueuer)
					comp, compErr = store.CompleteJob(t.Context(), "job-1", res, claimed.ClaimToken, api.WorkerMergeStatusNone, false, "", "", "")
				case 1:
					// Settlement before send.
					comp, compErr = store.CompleteJob(t.Context(), "job-1", res, claimed.ClaimToken, api.WorkerMergeStatusNone, false, "", "", "")
					receipt, sendErr = svc.Instruct(t.Context(), coord, workerrecords.Op{ID: "inst"}, workerops.Instruction{
						Worker: "surveyor", Instructions: "check edge case", Goal: "updated brief",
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
						}, enqueuer)
					}()
					go func() {
						defer wg.Done()
						<-start
						comp, compErr = store.CompleteJob(t.Context(), "job-1", res, claimed.ClaimToken, api.WorkerMergeStatusNone, false, "", "", "")
					}()
					close(start)
					wg.Wait()
				}

				testutil.FailErr(t, "send", sendErr)
				testutil.FailErr(t, "complete", compErr)
				if !comp.Committed {
					t.Fatal("completion did not commit")
				}

				// Verify the stored message's round equals receipt.Round (I17).
				msgs, err := records.History(t.Context(), coord, workerID, 0, 10)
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
					if comp.NextRound != 2 {
						t.Fatalf("send committed in round 1 but settlement admitted NextRound=%d, want 2", comp.NextRound)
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
