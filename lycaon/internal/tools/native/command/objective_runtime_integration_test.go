package command_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestObjectiveDelayedAfterJobsBackgroundCompletion(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"command"}})
	store := progress.NewSQLStore(f.Database)
	ledger := sourceledger.New(f.Database, t.TempDir(), sourceledger.Timing{})
	rev, rootDigest := sourceledger.VerificationState(t.Context(), ledger.Inventory, f.Dir)
	if rev == "" || rootDigest == "" {
		t.Fatal("fixture source identity unavailable")
	}

	// Real `&` background job: foreground launcher exits 0 immediately while
	// the `&` job outlives finish()'s nonblocking select and settles later via
	// Supervisor.AfterJobs.
	const bgCmd = "(sleep 0.25; exit 7) &"
	mutation, err := progress.PrepareMutation(map[string]any{
		"add": []any{map[string]any{"label": "Delayed background job"}},
		"objective": map[string]any{
			"artifact":  map[string]any{"kind": "source_tree", "identity": rootDigest, "version": rev},
			"predicate": map[string]any{"kind": "exit_status", "checker": bgCmd, "selector": "bg", "expected": "0"},
		},
	})
	testutil.FailErr(t, "prepare objective", err)
	added, err := store.Apply(t.Context(), f.Session, mutation, progress.ApplyOptions{TurnID: "turn-bg"})
	testutil.FailErr(t, "apply objective", err)
	objID := added.AddedItemIDs[0]

	f.Runtime.ProgressStore = store
	f.Runtime.RootSession = func(_ context.Context, s string) string { return s }
	runs := &verifyRunRecorder{}
	f.Runtime.SourceRuns = runs

	raw, err := f.Invoke(t, t.Context(), "command", map[string]any{
		"command":      bgCmd,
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

	// Immediately after attend() returns while the `&` job is still alive:
	// bound program MUST be visible as execution_state: "running" with omitted verdict.
	pending, err := f.Recorder.ListPendingProgramObjectives(t.Context(), f.Session)
	testutil.FailErr(t, "list pending while & job running", err)
	if len(pending) != 1 || pending[0].ProgramID != outcome.ProgramID {
		t.Fatalf("expected 1 running bound program before AfterJobs fires, got %+v", pending)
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
		t.Fatalf("expected running attempt with omitted verdict before AfterJobs exit, got %+v", runningSummary)
	}

	// Wait for the `&` job to exit and trigger Supervisor.AfterJobs -> settleDelayedVerification.
	deadline := time.Now().Add(5 * time.Second)
	var settlements []struct{ ProgramID, ExecutionState string }
	for time.Now().Before(deadline) {
		rows, err := f.Recorder.ListVerificationSettlements(t.Context(), f.Session)
		testutil.FailErr(t, "poll settlements after AfterJobs", err)
		if len(rows) > 0 {
			for _, r := range rows {
				settlements = append(settlements, struct{ ProgramID, ExecutionState string }{r.ProgramID, r.ExecutionState})
			}
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if len(settlements) != 1 || settlements[0].ProgramID != outcome.ProgramID || settlements[0].ExecutionState != "executed" {
		t.Fatalf("expected AfterJobs to settle bound program to executed, got %+v", settlements)
	}
	pendingAfter, err := f.Recorder.ListPendingProgramObjectives(t.Context(), f.Session)
	testutil.FailErr(t, "list pending after AfterJobs", err)
	if len(pendingAfter) != 0 {
		t.Fatalf("terminal program still listed as pending/running: %+v", pendingAfter)
	}

	// Re-running reconciliation / duplicate wake must keep exactly 1 attempt.
	testutil.FailErr(t, "reconcile after AfterJobs", verification.ReconcileTerminalObjectives(t.Context(), f.Session, f.Recorder, store))
	finalRows, err := f.Recorder.ListVerificationSettlements(t.Context(), f.Session)
	testutil.FailErr(t, "list final settlements", err)
	if len(finalRows) != 1 {
		t.Fatalf("expected exactly 1 settlement after duplicate wake/reconcile, got %d", len(finalRows))
	}
}

func TestCommandAndVerifyExactBindingThroughProgramRuntime(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"command", "verify"}})
	store := progress.NewSQLStore(f.Database)
	ledger := sourceledger.New(f.Database, t.TempDir(), sourceledger.Timing{})
	rev, rootDigest := sourceledger.VerificationState(t.Context(), ledger.Inventory, f.Dir)
	if rev == "" || rootDigest == "" {
		t.Fatal("fixture source identity unavailable")
	}
	f.Runtime.ProgressStore = store
	f.Runtime.RootSession = func(_ context.Context, s string) string { return s }

	for i, toolName := range []string{"command", "verify"} {
		t.Run(toolName, func(t *testing.T) {
			const cmdSrc = "external -- /usr/bin/true"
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

			// Assert BOTH progress.Store Decision.Status == "verified" AND settlement row!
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
			settlements, err := f.Recorder.ListVerificationSettlements(t.Context(), f.Session)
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
