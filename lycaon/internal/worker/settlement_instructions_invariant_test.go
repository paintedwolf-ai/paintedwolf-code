package worker

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type settlementFixture struct {
	sqlDB   *db.Store
	store   *SQLStore
	records *workerrecords.Store
	coord   workerrecords.Actor
	child   workerrecords.Actor
	worker  workerrecords.WorkerReceipt
}

func newSettlementFixture(t *testing.T, check SettlementAdmissionCheck) *settlementFixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "settlement.db")
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'repo-researcher', ?, ?, ?, 'coord', NULL)`,
		testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child session", err)

	svc := NewSQLServices(sqlDB, 4)
	records := workerrecords.New(sqlDB)
	svc.Store.SetWorkerRecords(records)
	if check != nil {
		svc.Store.SetSettlementAdmissionCheck(check)
	}
	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	child := workerrecords.Actor{SessionID: "child", Role: workerrecords.RoleWorker, PrincipalID: "child"}
	w, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create-w"}, workerrecords.WorkerSpec{
		Name: "scout", AgentType: "repo-researcher", ScopeMode: "read", ChildSessionID: "child",
	})
	testutil.FailErr(t, "create worker", err)
	return &settlementFixture{sqlDB: sqlDB, store: svc.Store, records: records, coord: coord, child: child, worker: w}
}

func (f *settlementFixture) enqueueAndClaim(t *testing.T, jobID string, admit bool) string {
	t.Helper()
	_, err := f.store.Enqueue(t.Context(), api.WorkerTask{
		ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "repo-researcher", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		Prompt: "work", Brief: "check the module", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue "+jobID, err)
	if admit {
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + jobID}, f.worker.WorkerID, workerrecords.RoundSpec{
			JobID: jobID, ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit "+jobID, err)
	}
	return f.claim(t, jobID)
}

func (f *settlementFixture) claim(t *testing.T, wantJobID string) string {
	t.Helper()
	claimed, err := f.store.ClaimNext(t.Context(), ClaimRequest{
		ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim "+wantJobID, err)
	if claimed == nil || claimed.ID != wantJobID {
		t.Fatalf("claimed = %+v, want %s", claimed, wantJobID)
	}
	return claimed.ClaimToken
}

func deliveredResult(legStatus string) api.WorkerResult {
	return api.WorkerResult{
		Status:           string(api.WorkerSummaryStatusComplete),
		Provenance:       workerstate.ResultProvenanceCompleteLeg,
		CompletionReport: &api.WorkerCompletionReport{LegStatus: legStatus, Brief: "done"},
	}
}

// Invariants I1 (full table at CompleteJob), I5 (stop/cancel wins over
// outstanding instructions), I7 (settled round with an outstanding instruction
// either admits a next round holding it or leaves the worker stopped with it
// still outstanding), and I15 (unshowable instructions start nothing).
func TestSettlementWithOutstandingInstructionsTable(t *testing.T) {
	cases := []struct {
		name            string
		resultStatus    string
		provenance      string
		legStatus       string
		sendInstruction bool
		instructionBody string
		blockIt         bool
		cancelRequested bool
		refusal         workerstate.NextRefusal
		wantNextRound   int64
		wantStartedBy   workerrecords.RoundStartedBy
		wantNextRefused workerstate.NextRefusal
		wantPriorLeg    string
		wantOutstanding bool
	}{
		{
			name:            "complete with outstanding admits instruction round",
			legStatus:       "complete",
			sendInstruction: true,
			wantNextRound:   2,
			wantStartedBy:   workerrecords.StartedByInstruction,
		},
		{
			name:            "complete with none stops",
			legStatus:       "complete",
			sendInstruction: false,
			wantNextRound:   0,
		},
		{
			name:            "blocked with outstanding admits instruction round carrying prior_leg_status",
			legStatus:       "blocked",
			sendInstruction: true,
			wantNextRound:   2,
			wantStartedBy:   workerrecords.StartedByInstruction,
			wantPriorLeg:    "blocked",
		},
		{
			name:            "blocked with none stops",
			legStatus:       "blocked",
			sendInstruction: false,
			wantNextRound:   0,
		},
		{
			name:            "partial with outstanding admits continuation round opening with instruction",
			legStatus:       "partial",
			sendInstruction: true,
			wantNextRound:   2,
			wantStartedBy:   workerrecords.StartedByContinuation,
		},
		{
			name:            "failed round with outstanding starts nothing and keeps it outstanding",
			resultStatus:    string(api.WorkerSummaryStatusFailed),
			legStatus:       "complete",
			sendInstruction: true,
			wantNextRound:   0,
			wantOutstanding: true,
		},
		{
			name:            "non-report provenance with outstanding starts nothing and keeps it outstanding",
			provenance:      "spend_limit",
			legStatus:       "complete",
			sendInstruction: true,
			wantNextRound:   0,
			wantOutstanding: true,
		},
		{
			name:            "host refusal comes before outstanding instruction",
			legStatus:       "complete",
			sendInstruction: true,
			refusal:         workerstate.RefusalSpendLimit,
			wantNextRound:   0,
			wantNextRefused: workerstate.RefusalSpendLimit,
			wantOutstanding: true,
		},
		{
			name:            "cancel requested wins over outstanding instruction (I5)",
			legStatus:       "complete",
			sendInstruction: true,
			cancelRequested: true,
			wantNextRound:   0,
			wantOutstanding: true,
		},
		{
			name:            "blocked message is not outstanding and starts nothing (I15)",
			legStatus:       "complete",
			sendInstruction: true,
			blockIt:         true,
			wantNextRound:   0,
		},
		{
			name:            "oversized instruction cannot be shown and starts nothing (I15)",
			legStatus:       "complete",
			sendInstruction: true,
			instructionBody: strings.Repeat("x", workerrecords.MaxFrameInstructionBytes+64),
			wantNextRound:   0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var check SettlementAdmissionCheck
			if tc.refusal != "" {
				check = func(context.Context, SettlementAdmissionRequest) (workerstate.NextRefusal, error) {
					return tc.refusal, nil
				}
			}
			f := newSettlementFixture(t, check)
			token := f.enqueueAndClaim(t, "job-1", true)

			var sentSeq int64
			if tc.sendInstruction {
				body := tc.instructionBody
				if body == "" {
					body = "follow-up check"
				}
				m, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: "msg-1"}, f.worker.WorkerID, workerrecords.MessageSpec{
					Body: body,
				})
				testutil.FailErr(t, "append instruction", err)
				sentSeq = m.Seq
				if tc.blockIt {
					testutil.FailErr(t, "block instruction", f.records.RecordBlock(t.Context(), f.child, f.worker.WorkerID, sentSeq, workerrecords.BlockReasonScreened))
				}
			}
			if tc.cancelRequested {
				now := timelayout.Format(time.Now().UTC())
				_, err := f.sqlDB.ExecContext(t.Context(), `UPDATE worker_jobs SET cancel_requested_at = ? WHERE id = 'job-1'`, now)
				testutil.FailErr(t, "mark cancel requested", err)
			}

			res := deliveredResult(tc.legStatus)
			if tc.resultStatus != "" {
				res.Status = tc.resultStatus
			}
			if tc.provenance != "" {
				res.Provenance = tc.provenance
			}
			comp, err := f.store.CompleteJob(t.Context(), "job-1", res, token, api.WorkerMergeStatusNone, false, "", "", "")
			testutil.FailErr(t, "complete job-1", err)
			if !comp.Committed {
				t.Fatal("completion did not commit")
			}
			if comp.NextRound != tc.wantNextRound || comp.NextRefused != tc.wantNextRefused {
				t.Fatalf("completion = %+v, want NextRound=%d NextRefused=%q", comp, tc.wantNextRound, tc.wantNextRefused)
			}

			if tc.wantNextRound > 0 {
				rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
				testutil.FailErr(t, "rounds", err)
				if len(rounds) != 2 || rounds[1].StartedBy != tc.wantStartedBy {
					t.Fatalf("rounds = %+v, want round 2 started_by=%q", rounds, tc.wantStartedBy)
				}
				frame, ok, err := f.records.RoundFrame(t.Context(), f.child)
				testutil.FailErr(t, "round 2 frame", err)
				if !ok || frame.Ordinal != 2 || frame.PriorLegStatus != tc.wantPriorLeg {
					t.Fatalf("frame = %+v (ok=%v), want ordinal=2 prior_leg=%q", frame, ok, tc.wantPriorLeg)
				}
				if tc.sendInstruction && (len(frame.Instructions) != 1 || frame.Instructions[0].Seq != sentSeq) {
					t.Fatalf("round 2 opening instructions = %+v, want seq %d", frame.Instructions, sentSeq)
				}
			} else if tc.wantOutstanding {
				// I7: worker stopped with instruction still outstanding.
				out, err := f.records.ListOutstanding(t.Context(), f.child, f.worker.WorkerID, workerrecords.OutstandingOptions{
					Limit: workerrecords.MaxPageMessages, MaxBytes: workerrecords.MaxHistoryPageBytes,
				})
				testutil.FailErr(t, "outstanding after stop", err)
				if len(out.Messages) != 1 || out.Messages[0].Seq != sentSeq {
					t.Fatalf("I7 violated: stopped worker outstanding = %+v, want seq %d", out.Messages, sentSeq)
				}
			}
		})
	}
}

// Invariant I15 (end-to-end settlement drain): an overflow backlog larger than
// MaxFrameInstructionBytes drains automatically across CompleteJob settlements
// in at most N rounds, and stops cleanly once every instruction has been shown.
func TestSettlementDrainsOverflowBacklogInBoundedRounds(t *testing.T) {
	f := newSettlementFixture(t, nil)
	token := f.enqueueAndClaim(t, "job-1", true)

	// Queue 7 instructions of 5000 bytes each (3 fit per 16 KiB opening bound).
	const total = 7
	for i := range total {
		_, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: fmt.Sprintf("ov-%d", i)}, f.worker.WorkerID, workerrecords.MessageSpec{
			Body: strings.Repeat(fmt.Sprintf("%d", i), 5000),
		})
		testutil.FailErr(t, "append overflow", err)
	}

	// Round 1 delivers complete without showing them -> opens round 2.
	comp, err := f.store.CompleteJob(t.Context(), "job-1", deliveredResult("complete"), token, api.WorkerMergeStatusNone, false, "", "", "")
	testutil.FailErr(t, "complete round 1", err)
	if comp.NextRound != 2 || comp.NextJobID == "" {
		t.Fatalf("round 1 comp = %+v, want next round 2", comp)
	}

	seen := map[int64]bool{}
	roundsRun := 0
	for comp.NextJobID != "" {
		roundsRun++
		if roundsRun > total {
			t.Fatalf("I15 violated: backlog of %d did not drain within %d rounds", total, total)
		}
		jobID := comp.NextJobID
		tok := f.claim(t, jobID)
		frame, ok, err := f.records.RoundFrame(t.Context(), f.child)
		testutil.FailErr(t, "frame "+jobID, err)
		if !ok || len(frame.Instructions) == 0 {
			t.Fatalf("round %d opened with no instructions", roundsRun+1)
		}
		refs := make([]workerrecords.MessageRef, 0, len(frame.Instructions))
		for _, inst := range frame.Instructions {
			if seen[inst.Seq] {
				t.Fatalf("instruction seq %d repeated in opening", inst.Seq)
			}
			seen[inst.Seq] = true
			refs = append(refs, workerrecords.MessageRef{WorkerID: f.worker.WorkerID, Seq: inst.Seq})
		}
		_, err = f.records.RecordReads(t.Context(), f.child, refs, workerrecords.ReadSourcePresented, "resp-"+jobID)
		testutil.FailErr(t, "record reads "+jobID, err)

		comp, err = f.store.CompleteJob(t.Context(), jobID, deliveredResult("complete"), tok, api.WorkerMergeStatusNone, false, "", "", "")
		testutil.FailErr(t, "complete "+jobID, err)
	}
	if len(seen) != total {
		t.Fatalf("shown %d instructions, want %d", len(seen), total)
	}
	if roundsRun != 3 {
		t.Fatalf("drained 7 x 5000B instructions in %d rounds, want 3 (3+3+1)", roundsRun)
	}
}
