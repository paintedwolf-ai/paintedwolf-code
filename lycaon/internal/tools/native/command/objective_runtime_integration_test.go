package command_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestObjectiveDelayedSettlementRunningToTerminalAndReload(t *testing.T) {
	program := programtest.NewWaitingProgram(programtest.NewManualClock(), programtest.SleepState(120*time.Second))
	f := newParkFixture(t, program)
	store := progress.NewSQLStore(f.Database)
	ledger := sourceledger.New(f.Database, t.TempDir(), sourceledger.Timing{})
	rev, rootDigest := sourceledger.VerificationState(t.Context(), ledger.Inventory, f.Dir)
	if rev == "" || rootDigest == "" {
		t.Fatal("fixture source identity unavailable")
	}

	const checkerCmd = "sleep 120"
	mutation, err := progress.PrepareMutation(map[string]any{
		"add": []any{map[string]any{"label": "Delayed check"}},
		"objective": map[string]any{
			"artifact":  map[string]any{"kind": "source_tree", "identity": rootDigest, "version": rev},
			"predicate": map[string]any{"kind": "exit_status", "checker": checkerCmd, "selector": "sleep", "expected": "0"},
		},
	})
	testutil.FailErr(t, "prepare objective", err)
	added, err := store.Apply(t.Context(), f.Session, mutation, progress.ApplyOptions{TurnID: "turn-delayed"})
	testutil.FailErr(t, "apply objective", err)
	objID := added.AddedItemIDs[0]

	f.Runtime.ProgressStore = store
	f.Runtime.RootSession = func(_ context.Context, s string) string { return s }
	runs := &verifyRunRecorder{}
	f.Runtime.SourceRuns = runs

	raw, err := f.Invoke(t, t.Context(), "command", map[string]any{
		"command":      checkerCmd,
		"verification": true,
		"objective_id": objID,
	}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		tc.Turn.UserIntentID = "turn-delayed"
		tc.Source.Observations = ledger.Inventory
		tc.Execution.VerificationCheck = true
		return f.Runtime.Run(ctx, "command", args, tc)
	})
	testutil.FailErr(t, "park bound command", err)
	var parked command.ParkedProgramResult
	testutil.FailErr(t, "decode parked result", json.Unmarshal([]byte(raw), &parked))
	recorded := <-f.parking.parked

	// Before terminal exit, the bound program MUST appear as execution_state: "running"
	// with omitted observed_verdict.
	pending, err := f.Recorder.ListPendingProgramObjectives(t.Context(), f.Session)
	testutil.FailErr(t, "list pending objectives while running", err)
	if len(pending) != 1 || pending[0].ProgramID != parked.ProgramID || pending[0].RunDisposition != "exact" {
		t.Fatalf("expected 1 running bound program, got %+v", pending)
	}
	snapRunning, err := store.Snapshot(t.Context(), f.Session)
	testutil.FailErr(t, "snapshot while running", err)
	runningSummary := verification.BuildVerificationSummary(verification.SummaryInput{
		Objectives:        snapRunning.Rows,
		RunningBindings:   pending,
		CurrentRevision:   rev,
		CurrentRootDigest: rootDigest,
		CurrentTurnID:     "turn-delayed",
	})
	if runningSummary == nil || len(runningSummary.Attempts) != 1 || runningSummary.Attempts[0].ExecutionState != "running" || runningSummary.Attempts[0].ObservedVerdict != "" {
		t.Fatalf("expected running attempt with omitted verdict before exit, got %+v", runningSummary)
	}

	// Release wait -> program settles through real ProgramRuntime.
	program.EndWait()
	_ = f.settledProgram(t, recorded)

	// After terminal settlement: no longer pending/running, and settled row is persisted.
	pendingAfter, err := f.Recorder.ListPendingProgramObjectives(t.Context(), f.Session)
	testutil.FailErr(t, "list pending after settlement", err)
	if len(pendingAfter) != 0 {
		t.Fatalf("terminal program still reported as pending/running: %+v", pendingAfter)
	}
	settlements, err := f.Recorder.ListVerificationSettlements(t.Context(), f.Session)
	testutil.FailErr(t, "list settlements after delayed exit", err)
	if len(settlements) != 1 || settlements[0].ProgramID != parked.ProgramID || settlements[0].ExecutionState != "executed" {
		t.Fatalf("expected 1 executed settlement after delayed exit, got %+v", settlements)
	}
	// Duplicate wake / idempotent replay must not double-count.
	inserted, err := f.Recorder.RecordVerificationSettlement(t.Context(), settlements[0])
	testutil.FailErr(t, "duplicate settlement replay", err)
	if inserted {
		t.Fatal("duplicate terminal settlement should not insert a second row")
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

	for _, toolName := range []string{"command", "verify"} {
		t.Run(toolName, func(t *testing.T) {
			const cmdSrc = "true"
			turnID := "turn-" + toolName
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
				tc.Turn.UserIntentID = turnID
				tc.Source.Observations = ledger.Inventory
				tc.Execution.VerificationCheck = true
				return f.Runtime.Run(ctx, toolName, a, tc)
			})
			testutil.FailErr(t, "invoke "+toolName, err)

			settlements, err := f.Recorder.ListVerificationSettlements(t.Context(), f.Session)
			testutil.FailErr(t, "list settlements", err)
			var found bool
			for _, s := range settlements {
				if s.ObjectiveID == objID && s.RunDisposition == "exact" && s.ExecutionState == "executed" && s.ObservedVerdict == "passed" {
					found = true
				}
			}
			if !found {
				t.Fatalf("expected exact executed settlement for %s (%s), got %+v", toolName, objID, settlements)
			}
		})
	}
}
