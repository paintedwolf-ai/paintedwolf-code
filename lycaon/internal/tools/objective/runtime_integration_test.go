package objective_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

type noopSourceRunRecorder struct{}

func (noopSourceRunRecorder) RecordSourceRunEvidence(context.Context, string, *api.Session, string, tools.SourceRunCapture) {
}

// jobHandoffs hands every unjoined job to the caller by its own handle.
type jobHandoffs struct{}

func (jobHandoffs) HandoffCommand(_ context.Context, _ tools.ToolContext, handle string, cursor int64) (command.DerivedCommandHandoff, bool, error) {
	return jobHandoffs{}.HandoffBound(handle, cursor), true, nil
}

func (jobHandoffs) HandoffBound(handle string, cursor int64) command.DerivedCommandHandoff {
	return command.DerivedCommandHandoff{Handle: handle, WatchHandle: "watch-" + handle, OutputCursor: cursor}
}

func (jobHandoffs) ReconcileShellJoin(context.Context, tools.ToolContext, string) error { return nil }

func TestObjectiveDelayedAfterJobsBackgroundCompletion(t *testing.T) {
	for _, tc := range []struct {
		name        string
		bgCmd       string
		wantJobExit int
	}{
		{
			name:        "background_job_exits_7",
			bgCmd:       "(while [ ! -f \"$scratch/release.gate\" ]; do sleep 0.02; done; exit 7) &",
			wantJobExit: 7,
		},
		{
			name:        "background_job_exits_0",
			bgCmd:       "(while [ ! -f \"$scratch/release.gate\" ]; do sleep 0.02; done; exit 0) &",
			wantJobExit: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := programtest.New(t, programtest.Options{Tools: []string{"command"}})
			store := progress.NewSQLStore(f.Database)
			bindings := f.Recorder.VerificationBindings()
			ledger := sourceledger.New(f.Database, t.TempDir(), sourceledger.Timing{})
			t.Cleanup(func() { testutil.FailErr(t, "close source snapshot store", ledger.Snapshots.Close()) })
			rev, rootDigest := sourceledger.VerificationState(t.Context(), ledger.Inventory, f.Dir)
			if rev == "" || rootDigest == "" {
				t.Fatal("fixture source identity unavailable")
			}

			// Gate lives in session scratch outside f.Dir so releasing it keeps
			// the workspace source revision stable across delayed settlement.
			gatePath := filepath.Join(f.ScratchDir, "release.gate")
			mutation, err := progress.PrepareMutation(map[string]any{
				"add": []any{map[string]any{"label": "Delayed background job"}},
				"objective": map[string]any{
					"artifact":  map[string]any{"kind": "source_tree", "identity": rootDigest, "version": rev},
					"predicate": map[string]any{"kind": "exit_status", "checker": tc.bgCmd, "selector": "bg", "expected": "0"},
				},
			})
			testutil.FailErr(t, "prepare objective", err)
			added, err := store.Apply(t.Context(), f.Session, mutation, progress.ApplyOptions{TurnID: "turn-bg"})
			testutil.FailErr(t, "apply objective", err)
			objID := added.AddedItemIDs[0]

			f.Runtime.ProgressStore = store
			f.Runtime.RootSession = func(_ context.Context, s string) string { return s }
			f.Runtime.SourceRuns = noopSourceRunRecorder{}
			f.Runtime.SetDerivedWatches(jobHandoffs{})

			raw, err := f.Invoke(t, t.Context(), "command", map[string]any{
				"command":      tc.bgCmd,
				"verification": true,
				"objective_id": objID,
			}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
				tc.Turn.UserIntentID = "turn-bg"
				tc.Source.Observations = ledger.Inventory
				tc.Execution.VerificationCheck = true
				return f.Runtime.Run(ctx, "command", args, tc)
			})
			testutil.FailErr(t, "launch & background bound command", err)
			var outcome command.ProgramOutcome
			testutil.FailErr(t, "decode immediate outcome", json.Unmarshal([]byte(raw), &outcome))
			if outcome.Status != 0 || len(outcome.BackgroundJobs) != 1 {
				t.Fatalf("foreground launch outcome = %+v, want status 0 and 1 background job", outcome)
			}

			// While release.gate does not exist, the `&` job is guaranteed still running:
			// bound program MUST be visible as execution_state: "running" with omitted verdict.
			pending, err := bindings.ListPendingProgramObjectives(t.Context(), f.Session)
			testutil.FailErr(t, "list pending while gate closed", err)
			if len(pending) != 1 || pending[0].ProgramID != outcome.ProgramID {
				t.Fatalf("expected 1 running bound program before gate release, got %+v", pending)
			}
			snapRunning, err := store.Snapshot(t.Context(), f.Session)
			testutil.FailErr(t, "snapshot while running", err)
			runningSummary := verification.BuildVerificationSummary(verification.SummaryInput{
				Objectives:        snapRunning.Rows,
				RunningBindings:   pending,
				CurrentRevision:   rev,
				CurrentRootDigest: rootDigest,
				CurrentTurnID:     "turn-bg",
			})
			if runningSummary == nil || len(runningSummary.Attempts) != 1 || runningSummary.Attempts[0].ExecutionState != "running" || runningSummary.Attempts[0].ObservedVerdict != "" {
				t.Fatalf("expected running attempt with omitted verdict before gate release, got %+v", runningSummary)
			}

			// Release the gate file in scratch so the `&` job finishes with wantJobExit
			// and triggers Supervisor.AfterJobs without mutating the workspace tree.
			testutil.FailErr(t, "create release gate", os.WriteFile(gatePath, []byte("go\n"), 0o600))
			jobExit, jobStopped, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, outcome.BackgroundJobs[0].Handle)
			testutil.FailErr(t, "wait for background job", err)
			if jobStopped || jobExit != tc.wantJobExit {
				t.Fatalf("background job exit = %d (stopped=%v), want %d", jobExit, jobStopped, tc.wantJobExit)
			}

			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				rows, err := bindings.ListVerificationSettlements(t.Context(), f.Session)
				testutil.FailErr(t, "poll settlements after gate release", err)
				if len(rows) > 0 {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			settlements, err := bindings.ListVerificationSettlements(t.Context(), f.Session)
			testutil.FailErr(t, "list settlements after AfterJobs", err)
			if len(settlements) != 1 || settlements[0].ProgramID != outcome.ProgramID || settlements[0].ObjectiveID != objID || settlements[0].ExecutionState != api.VerificationExecutionStateExecuted {
				t.Fatalf("expected AfterJobs to settle bound program to executed, got %+v", settlements)
			}
			revAfter, rootAfter := sourceledger.VerificationState(t.Context(), ledger.Inventory, f.Dir)
			if revAfter != rev || rootAfter != rootDigest {
				t.Fatalf("workspace source identity changed across scratch gate: (%s,%s) -> (%s,%s)", rev, rootDigest, revAfter, rootAfter)
			}
			if settlements[0].SourceRevision != rev || settlements[0].SourceRootDigest != rootDigest {
				t.Fatalf("settlement source attribution = (%s,%s), want (%s,%s)", settlements[0].SourceRevision, settlements[0].SourceRootDigest, rev, rootDigest)
			}
			if settlements[0].ChildReceiptID != "" || settlements[0].AssertionSatisfied != nil || settlements[0].ObjectiveDecision != "" {
				t.Fatalf("compound & launcher should not certify via matching child: %+v", settlements[0])
			}
			pendingAfter, err := bindings.ListPendingProgramObjectives(t.Context(), f.Session)
			testutil.FailErr(t, "list pending after AfterJobs", err)
			if len(pendingAfter) != 0 {
				t.Fatalf("terminal program still listed as pending/running: %+v", pendingAfter)
			}

			snapFinal, err := store.Snapshot(t.Context(), f.Session)
			testutil.FailErr(t, "snapshot after AfterJobs", err)
			var objRow *progress.Row
			for i := range snapFinal.Rows {
				if snapFinal.Rows[i].ID == objID {
					objRow = &snapFinal.Rows[i]
					break
				}
			}
			if objRow == nil || objRow.Verification == nil {
				t.Fatalf("objective %s missing from progress snapshot: %+v", objID, snapFinal.Rows)
			}
			if objRow.Verification.Decision.Status == "verified" {
				t.Fatalf("launcher exit 0 erroneously certified objective (job exit %d): %+v", tc.wantJobExit, objRow.Verification)
			}
			finalSummary := verification.BuildVerificationSummary(verification.SummaryInput{
				Objectives:        snapFinal.Rows,
				Settlements:       settlements,
				CurrentRevision:   rev,
				CurrentRootDigest: rootDigest,
				CurrentTurnID:     "turn-bg",
			})
			if finalSummary == nil || finalSummary.RequestedCheck == nil || finalSummary.RequestedCheck.Decision == "verified" {
				t.Fatalf("verification_summary should not show verified for compound & launch (job exit %d): %+v", tc.wantJobExit, finalSummary)
			}
			if len(finalSummary.Attempts) != 1 || finalSummary.Attempts[0].ExecutionState != "executed" {
				t.Fatalf("expected 1 executed attempt in verification_summary, got %+v", finalSummary.Attempts)
			}

			// Re-running settlement idempotently keeps exactly 1 attempt.
			inserted, err := bindings.RecordVerificationSettlement(t.Context(), settlements[0])
			testutil.FailErr(t, "idempotent settlement replay", err)
			if inserted {
				t.Fatal("replayed authoritative settlement must be a no-op")
			}
		})
	}
}

func TestCommandAndVerifyExactBindingThroughProgramRuntime(t *testing.T) {
	// sleep 0 is a native ProgramRuntime operation that records a real child
	// execution in invocation_program_executions on both macOS and AppArmor Linux.
	const cmdSrc = "sleep 0"

	f := programtest.New(t, programtest.Options{Tools: []string{"command", "verify"}})
	store := progress.NewSQLStore(f.Database)
	bindings := f.Recorder.VerificationBindings()
	ledger := sourceledger.New(f.Database, t.TempDir(), sourceledger.Timing{})
	t.Cleanup(func() { testutil.FailErr(t, "close source snapshot store", ledger.Snapshots.Close()) })
	rev, rootDigest := sourceledger.VerificationState(t.Context(), ledger.Inventory, f.Dir)
	if rev == "" || rootDigest == "" {
		t.Fatal("fixture source identity unavailable")
	}
	f.Runtime.ProgressStore = store
	f.Runtime.RootSession = func(_ context.Context, s string) string { return s }

	for i, toolName := range []string{"command", "verify"} {
		t.Run(toolName, func(t *testing.T) {
			turnID := "turn-" + toolName
			asstID := "asst-" + toolName
			now := time.Now().UTC().Format(time.RFC3339Nano)
			ordBase := i*2 + 1
			_, err := f.Database.ExecContext(t.Context(), `
				INSERT INTO session_entries (id, session_id, ord, created_at)
				VALUES (?, ?, ?, ?), (?, ?, ?, ?)`,
				"entry-"+turnID, f.Session, ordBase, now,
				"entry-"+asstID, f.Session, ordBase+1, now)
			testutil.FailErr(t, "seed turn entries", err)
			_, err = f.Database.ExecContext(t.Context(), `
				INSERT INTO messages (id, entry_id, session_id, role, origin, authority, trust_tier, kind, content, seq, ord, ts)
				VALUES (?, ?, ?, 'user', 'user', 'user', 'trusted', 'message', 'verify', ?, ?, ?),
				       (?, ?, ?, 'assistant', 'model', 'none', 'untrusted', 'message', 'running', ?, ?, ?)`,
				turnID, "entry-"+turnID, f.Session, ordBase, ordBase, now,
				asstID, "entry-"+asstID, f.Session, ordBase+1, ordBase+1, now)
			testutil.FailErr(t, "seed turn messages", err)

			mut, err := progress.PrepareMutation(map[string]any{
				"add": []any{map[string]any{"label": "Check via " + toolName}},
				"objective": map[string]any{
					"artifact":  map[string]any{"kind": "source_tree", "identity": rootDigest, "version": rev},
					"predicate": map[string]any{"kind": "exit_status", "checker": cmdSrc, "selector": "true", "expected": "0"},
				},
			})
			testutil.FailErr(t, "prepare objective", err)
			added, err := store.Apply(t.Context(), f.Session, mut, progress.ApplyOptions{TurnID: turnID})
			testutil.FailErr(t, "apply objective", err)
			objID := added.AddedItemIDs[0]

			args := map[string]any{"command": cmdSrc, "objective_id": objID}
			if toolName == "command" {
				args["verification"] = true
			}
			_, err = f.Invoke(t, t.Context(), toolName, args, func(ctx context.Context, a map[string]any, tc tools.ToolContext) (string, error) {
				_, updErr := f.Database.ExecContext(ctx, `UPDATE invocation_receipts SET assistant_message_id = ? WHERE id = ?`, asstID, tc.Invocation.ID)
				testutil.FailErr(t, "bind receipt assistant message", updErr)
				tc.Turn.UserIntentID = turnID
				tc.Source.Observations = ledger.Inventory
				tc.Execution.VerificationCheck = true
				return f.Runtime.Run(ctx, toolName, a, tc)
			})
			testutil.FailErr(t, "invoke "+toolName, err)

			snap, err := store.Snapshot(t.Context(), f.Session)
			testutil.FailErr(t, "snapshot after "+toolName, err)
			var verified bool
			for _, row := range snap.Rows {
				if row.ID == objID && row.Verification != nil && row.Verification.Decision.Status == "verified" {
					verified = true
				}
			}
			if !verified {
				t.Fatalf("expected progress objective %s to be verified via %s, got %+v", objID, toolName, snap.Rows)
			}
			settlements, err := bindings.ListVerificationSettlements(t.Context(), f.Session)
			testutil.FailErr(t, "list settlements", err)
			var found bool
			for _, s := range settlements {
				if s.ObjectiveID == objID && s.RunDisposition == "exact" && s.ExecutionState == "executed" && s.ObjectiveDecision == "verified" && s.AssertionSatisfied != nil && *s.AssertionSatisfied && s.ChildReceiptID != "" {
					found = true
				}
			}
			if !found {
				t.Fatalf("expected exact verified settlement for %s (%s), got %+v", toolName, objID, settlements)
			}
		})
	}
}
