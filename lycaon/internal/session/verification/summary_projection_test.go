package verification

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testdbfixture"
	"github.com/lycaon/lycaon/pkg/api"
)

func intPtr(v int) *int    { return &v }
func boolPtr(v bool) *bool { return &v }

func makeObjectiveRow(id, label, turnID, identity, version, kind, selector, expected, decision, reason string) progress.Row {
	return progress.Row{
		ID:    id,
		State: progress.ProgressStatePending,
		Label: label,
		Verification: &progress.VerificationRecord{
			DeclaredAt: time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC),
			Objective: progress.VerificationObjective{
				SessionID: "sess-1",
				TurnID:    turnID,
				ItemID:    id,
				Artifact: progress.VerificationArtifact{
					Kind:     "source_tree",
					Identity: identity,
					Version:  version,
				},
				Predicate: progress.VerificationPredicate{
					Kind:     kind,
					Selector: selector,
					Expected: expected,
				},
			},
			Decision: progress.VerificationDecision{
				Status: decision,
				Reason: reason,
			},
		},
	}
}

func TestBuildVerificationSummaryA1MixedOutcomesAndCap(t *testing.T) {
	base := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	obj := makeObjectiveRow("p1", "Full gate", "turn-1", "repo-root", "rev-1", "exit_status", "full-gate", "0", "failed", "")

	settlements := []invocation.VerificationSettlement{
		{
			ProgramID: "prog-full", TerminalOccurrenceID: "program_settled:prog-full",
			SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-1", ObjectiveID: "p1", ToolCallID: "call-full",
			RunDisposition: "exact", ExecutionState: "executed", ObservedVerdict: "failed", ObjectiveDecision: "failed",
			ExitCode: intPtr(255), AssertionSatisfied: boolPtr(false),
			SourceRevision: "rev-1", SourceRootDigest: "repo-root", Subject: "repo-root",
			DetailRef: "output:prog-full:stdout", DisplayName: "tox -e full", SettledAt: base.Add(1 * time.Minute),
		},
	}
	// Add 7 passing related variants (>6 cap) after the failed full run.
	for i := 1; i <= 7; i++ {
		id := "prog-var-" + string(rune('0'+i))
		settlements = append(settlements, invocation.VerificationSettlement{
			ProgramID: id, TerminalOccurrenceID: "program_settled:" + id,
			SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-1", ObjectiveID: "p1", ToolCallID: "call-" + id,
			RunDisposition: "related", ExecutionState: "executed", ObservedVerdict: "passed",
			ExitCode: intPtr(0), SourceRevision: "rev-1", SourceRootDigest: "repo-root", Subject: "repo-root",
			DisplayName: "pytest subset-" + string(rune('0'+i)), SettledAt: base.Add(time.Duration(i+1) * time.Minute),
		})
	}
	// Add a blocked related pre-spawn rerun at the end.
	settlements = append(settlements, invocation.VerificationSettlement{
		ProgramID: "call-docker-refused", TerminalOccurrenceID: "pre_spawn_refusal:call-docker-refused",
		SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-1", ObjectiveID: "p1", ToolCallID: "call-docker-refused",
		RunDisposition: "related", ExecutionState: "unstarted", ObservedVerdict: "",
		SourceRevision: "rev-1", SourceRootDigest: "repo-root", Subject: "repo-root",
		RefusalCode: "CAPABILITY_REFUSED", DisplayName: "tox -e unit_docker", SettledAt: base.Add(10 * time.Minute),
	})

	summary := BuildVerificationSummary(SummaryInput{
		Objectives:        []progress.Row{obj},
		Settlements:       settlements,
		CurrentRevision:   "rev-1",
		CurrentRootDigest: "repo-root",
		IntentBoundary:    base,
		CurrentTurnID:     "turn-1",
	})
	if summary == nil || summary.RequestedCheck == nil {
		t.Fatalf("expected non-nil summary and requested_check")
	}
	if summary.RequestedCheck.Decision != "failed" || summary.RequestedCheck.ObjectiveID != "p1" {
		t.Fatalf("headline should remain failed p1, got %+v", summary.RequestedCheck)
	}
	if len(summary.Attempts) != MaxSummaryAttempts {
		t.Fatalf("expected %d attempts, got %d", MaxSummaryAttempts, len(summary.Attempts))
	}
	// Total unique candidates = 1 exact + 7 variants + 1 blocked = 9; 6 shown => 3 omitted.
	if summary.OmittedCount != 3 {
		t.Fatalf("expected omitted_count=3, got %d", summary.OmittedCount)
	}
	// Pass 1: failed exact check MUST survive despite 8 newer attempts.
	first := summary.Attempts[0]
	if first.CheckRef != "call-full" || first.RunDisposition != "exact" || first.ObservedVerdict != "failed" || first.ExitCode == nil || *first.ExitCode != 255 {
		t.Fatalf("Pass 1 failed exact check not preserved: %+v", first)
	}
	// Pass 2: latest subsequent attempt (blocked docker rerun) has execution_state=unstarted and NO observed_verdict.
	second := summary.Attempts[1]
	if second.CheckRef != "call-docker-refused" || second.RunDisposition != "related" || second.ExecutionState != "unstarted" || second.ObservedVerdict != "" || second.RefusalCode != "CAPABILITY_REFUSED" {
		t.Fatalf("Pass 2 blocked rerun wrong shape: %+v", second)
	}
}

func TestBuildVerificationSummarySevenObjectivesPriorityAndCap(t *testing.T) {
	base := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	objectives := []progress.Row{
		makeObjectiveRow("p1", "Skipped 1", "turn-1", "root", "rev-1", "exit_status", "s1", "0", "skipped", ""),
		makeObjectiveRow("p2", "Verified 1", "turn-1", "root", "rev-1", "exit_status", "s2", "0", "verified", ""),
		makeObjectiveRow("p3", "Failed 1", "turn-1", "root", "rev-1", "exit_status", "s3", "0", "failed", ""),
		makeObjectiveRow("p4", "Unverified 1", "turn-1", "root", "rev-1", "exit_status", "s4", "0", "unverified", ""),
		makeObjectiveRow("p5", "Failed 2", "turn-1", "root", "rev-1", "exit_status", "s5", "0", "failed", ""),
		makeObjectiveRow("p6", "Verified 2", "turn-1", "root", "rev-1", "exit_status", "s6", "0", "verified", ""),
		makeObjectiveRow("p7", "Unverified 2", "turn-1", "root", "rev-1", "exit_status", "s7", "0", "unverified", ""),
	}
	var settlements []invocation.VerificationSettlement
	for i, row := range objectives {
		settlements = append(settlements, invocation.VerificationSettlement{
			ProgramID: "prog-" + row.ID, TerminalOccurrenceID: "program_settled:prog-" + row.ID,
			SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-1", ObjectiveID: row.ID, ToolCallID: "call-" + row.ID,
			RunDisposition: "exact", ExecutionState: "executed", ObservedVerdict: "passed", ObjectiveDecision: row.Verification.Decision.Status,
			ExitCode: intPtr(0), SourceRevision: "rev-1", SourceRootDigest: "root", Subject: "root",
			DisplayName: row.Label, SettledAt: base.Add(time.Duration(i+1) * time.Minute),
		})
	}
	summary := BuildVerificationSummary(SummaryInput{
		Objectives:        objectives,
		Settlements:       settlements,
		CurrentRevision:   "rev-1",
		CurrentRootDigest: "root",
		IntentBoundary:    base,
		CurrentTurnID:     "turn-1",
	})
	if len(summary.Attempts) != MaxSummaryAttempts || summary.OmittedCount != 1 {
		t.Fatalf("expected 6 attempts + 1 omitted, got %d + %d", len(summary.Attempts), summary.OmittedCount)
	}
	// Expected stable priority order: failed (p3, p5) > unverified (p4, p7) > verified (p2, p6); p1 (skipped) omitted.
	wantOrder := []string{"p3", "p5", "p4", "p7", "p2", "p6"}
	for i, want := range wantOrder {
		if summary.Attempts[i].ObjectiveID != want {
			t.Fatalf("slot %d: want %s, got %s", i, want, summary.Attempts[i].ObjectiveID)
		}
	}
}

func TestBuildVerificationSummaryNoExactRunYetAndExactVsRelatedBlocked(t *testing.T) {
	base := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	obj := makeObjectiveRow("p1", "Full gate", "turn-1", "root", "rev-1", "exit_status", "full", "0", "unverified", "blocked")
	settlements := []invocation.VerificationSettlement{
		{
			ProgramID: "call-exact-blocked", TerminalOccurrenceID: "pre_spawn_refusal:call-exact-blocked",
			SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-1", ObjectiveID: "p1", ToolCallID: "call-exact-blocked",
			RunDisposition: "exact", ExecutionState: "unstarted", ObservedVerdict: "", ObjectiveDecision: "unverified",
			SourceRevision: "rev-1", SourceRootDigest: "root", Subject: "root",
			RefusalCode: "SANDBOX_REFUSED", DisplayName: "tox -e full", SettledAt: base.Add(1 * time.Minute),
		},
		{
			ProgramID: "call-related-blocked", TerminalOccurrenceID: "pre_spawn_refusal:call-related-blocked",
			SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-1", ObjectiveID: "p1", ToolCallID: "call-related-blocked",
			RunDisposition: "related", ExecutionState: "unstarted", ObservedVerdict: "",
			SourceRevision: "rev-1", SourceRootDigest: "root", Subject: "root",
			RefusalCode: "CAPABILITY_REFUSED", DisplayName: "tox -e unit_docker", SettledAt: base.Add(2 * time.Minute),
		},
	}
	summary := BuildVerificationSummary(SummaryInput{
		Objectives:        []progress.Row{obj},
		Settlements:       settlements,
		CurrentRevision:   "rev-1",
		CurrentRootDigest: "root",
		IntentBoundary:    base,
		CurrentTurnID:     "turn-1",
	})
	if len(summary.Attempts) != 2 || summary.OmittedCount != 0 {
		t.Fatalf("expected 2 blocked attempts, got %+v", summary)
	}
	foundExact, foundRelated := false, false
	for _, a := range summary.Attempts {
		if a.ObservedVerdict != "" || a.ExecutionState != "unstarted" {
			t.Fatalf("unstarted attempt must omit observed_verdict: %+v", a)
		}
		if a.CheckRef == "call-exact-blocked" && a.RunDisposition == "exact" && a.Coverage == "declared_objective" {
			foundExact = true
		}
		if a.CheckRef == "call-related-blocked" && a.RunDisposition == "related" && a.Coverage == "related_attempt" {
			foundRelated = true
		}
	}
	if !foundExact || !foundRelated {
		t.Fatalf("expected both exact and related blocked attempts: %+v", summary.Attempts)
	}
}

func TestBuildVerificationSummaryA2StaleUnknownAndAssertionDistinctions(t *testing.T) {
	base := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	obj := makeObjectiveRow("p1", "Expected exit 1", "turn-1", "root", "rev-2", "exit_status", "check", "1", "failed", "")
	settlements := []invocation.VerificationSettlement{
		// Prior-intent exact pass MUST NOT win Pass 1 current exact slot.
		{
			ProgramID: "prog-prior", TerminalOccurrenceID: "program_settled:prog-prior",
			SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-0", ObjectiveID: "p1", ToolCallID: "call-prior",
			RunDisposition: "exact", ExecutionState: "executed", ObservedVerdict: "passed", ObjectiveDecision: "verified",
			ExitCode: intPtr(1), AssertionSatisfied: boolPtr(true),
			SourceRevision: "rev-2", SourceRootDigest: "root", Subject: "root",
			DisplayName: "check prior", SettledAt: base.Add(-1 * time.Minute),
		},
		// Current failure on rev-2.
		{
			ProgramID: "prog-curr-fail", TerminalOccurrenceID: "program_settled:prog-curr-fail",
			SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-1", ObjectiveID: "p1", ToolCallID: "call-curr-fail",
			RunDisposition: "exact", ExecutionState: "executed", ObservedVerdict: "failed", ObjectiveDecision: "failed",
			ExitCode: intPtr(2), AssertionSatisfied: boolPtr(false),
			SourceRevision: "rev-2", SourceRootDigest: "root", Subject: "root",
			DisplayName: "check current fail", SettledAt: base.Add(1 * time.Minute),
		},
		// Late stale success from rev-1 MUST NOT win Pass 1 current exact slot.
		{
			ProgramID: "prog-stale", TerminalOccurrenceID: "program_settled:prog-stale",
			SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-1", ObjectiveID: "p1", ToolCallID: "call-stale",
			RunDisposition: "exact", ExecutionState: "executed", ObservedVerdict: "passed", ObjectiveDecision: "unverified",
			ExitCode: intPtr(1), AssertionSatisfied: boolPtr(false),
			SourceRevision: "rev-1", SourceRootDigest: "root", Subject: "root",
			DisplayName: "check stale rev-1", SettledAt: base.Add(2 * time.Minute),
		},
		// Unknown source identity attempt.
		{
			ProgramID: "prog-unknown", TerminalOccurrenceID: "program_settled:prog-unknown",
			SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-1", ObjectiveID: "p1", ToolCallID: "call-unknown",
			RunDisposition: "related", ExecutionState: "executed", ObservedVerdict: "unverifiable",
			ExitCode: intPtr(0), AssertionSatisfied: boolPtr(false),
			SourceRevision: "", SourceRootDigest: "", Subject: "root",
			DisplayName: "go test -json ./empty", SettledAt: base.Add(3 * time.Minute),
		},
	}
	summary := BuildVerificationSummary(SummaryInput{
		Objectives:        []progress.Row{obj},
		Settlements:       settlements,
		CurrentRevision:   "rev-2",
		CurrentRootDigest: "root",
		IntentBoundary:    base,
		CurrentTurnID:     "turn-1",
	})
	// Pass 1 selects the current-turn matching rev-2 failure over stale or prior-intent runs.
	if summary.Attempts[0].CheckRef != "call-curr-fail" {
		t.Fatalf("Pass 1 picked wrong receipt: %+v", summary.Attempts[0])
	}
	var sawStale, sawUnknown bool
	for _, a := range summary.Attempts {
		if a.CheckRef == "call-stale" {
			sawStale = true
			if a.SourceMatch != string(SourceChanged) || a.ObservedVersion != "rev-1" {
				t.Fatalf("stale attempt should have different_source and rev-1: %+v", a)
			}
		}
		if a.CheckRef == "call-unknown" {
			sawUnknown = true
			if a.SourceMatch != string(SourceUnknown) || a.ObservedVerdict != "unverifiable" || a.ExitCode == nil || *a.ExitCode != 0 || a.AssertionSatisfied == nil || *a.AssertionSatisfied {
				t.Fatalf("unknown/zero-exit-no-assertions attempt wrong: %+v", a)
			}
		}
	}
	if !sawStale || !sawUnknown {
		t.Fatalf("missing stale or unknown attempts in %+v", summary.Attempts)
	}
}

func TestBuildVerificationSummaryA4A8DedupLegacyScreeningAndModelIsolation(t *testing.T) {
	base := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	// Model-authored checklist row with done state and inline [verify: passed] marker (NO host Verification).
	modelRow := progress.Row{
		ID:    "p1",
		State: progress.ProgressStateDone,
		Label: "All tests pass [verify: passed]",
	}
	// Duplicate settlement + matching evidence record for the same program/tool_call_id.
	settlements := []invocation.VerificationSettlement{
		{
			ProgramID: "prog-1", TerminalOccurrenceID: "program_settled:prog-1",
			SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-1", ToolCallID: "call-1",
			RunDisposition: "observation", ExecutionState: "executed", ObservedVerdict: "passed",
			ExitCode: intPtr(0), SourceRevision: "rev-1", SourceRootDigest: "root",
			DetailRef: "invalid detail ref with spaces", DisplayName: "TOKEN=secret123 go test ./...",
			SettledAt: base.Add(1 * time.Minute),
		},
		// Exact duplicate wake for same (program_id, terminal_occurrence_id).
		{
			ProgramID: "prog-1", TerminalOccurrenceID: "program_settled:prog-1",
			SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-1", ToolCallID: "call-1",
			RunDisposition: "observation", ExecutionState: "executed", ObservedVerdict: "passed",
			ExitCode: intPtr(0), SourceRevision: "rev-1", SourceRootDigest: "root",
			DisplayName: "TOKEN=secret123 go test ./...", SettledAt: base.Add(1 * time.Minute),
		},
	}
	records := []evidence.Record{
		// Duplicate evidence record for call-1 / prog-1 — must NOT double-count.
		{
			GateType: string(evidence.GateTypeVerify), GateVerdict: string(evidence.GateVerdictPassed),
			RecordedAt: base.Add(1 * time.Minute).Format(time.RFC3339Nano),
			Artifacts: map[string]any{
				"producer": ProducerCommand, "is_check": true, "check_id": "call-1", "program_id": "prog-1",
				"command": "go test ./...", "cwd": ".", "source_revision": "rev-1", "source_root_digest": "root",
			},
		},
		// Legacy configured project check without objective binding.
		{
			GateType: string(evidence.GateTypeVerify), GateVerdict: string(evidence.GateVerdictPassed),
			RecordedAt: base.Add(2 * time.Minute).Format(time.RFC3339Nano),
			Artifacts: map[string]any{
				"producer": ProducerVerify, "is_check": true, "check_id": "legacy-project",
				"command": "go test ./...", "cwd": ".", "exit_code": 0,
				"source_revision": "rev-1", "source_root_digest": "root",
			},
		},
		// Legacy unbound observation.
		{
			GateType: string(evidence.GateTypeVerify), GateVerdict: string(evidence.GateVerdictFailed),
			RecordedAt: base.Add(3 * time.Minute).Format(time.RFC3339Nano),
			Artifacts: map[string]any{
				"producer": ProducerCommand, "is_check": true, "check_id": "legacy-obs",
				"command": "pytest tests/one.py", "cwd": ".", "exit_code": 1,
				"source_revision": "rev-1", "source_root_digest": "root",
			},
		},
	}

	summary := BuildVerificationSummary(SummaryInput{
		Objectives:              []progress.Row{modelRow},
		Settlements:             settlements,
		Records:                 records,
		ConfiguredVerifyCommand: "go test ./...",
		CurrentRevision:         "rev-1",
		CurrentRootDigest:       "root",
		IntentBoundary:          base,
		CurrentTurnID:           "turn-1",
		Screen: func(s string) string {
			return strings.ReplaceAll(s, "secret123", "[REDACTED]")
		},
	})
	// Model checklist row must NOT create a requested_check.
	if summary.RequestedCheck != nil {
		t.Fatalf("model-authored checklist injected requested_check: %+v", summary.RequestedCheck)
	}
	// Exactly 3 unique attempts (call-1 once, legacy-project, legacy-obs).
	if len(summary.Attempts) != 3 || summary.OmittedCount != 0 {
		t.Fatalf("expected 3 unique attempts, got %d (omitted=%d): %+v", len(summary.Attempts), summary.OmittedCount, summary.Attempts)
	}
	for _, a := range summary.Attempts {
		if strings.Contains(a.DisplayName, "secret123") {
			t.Fatalf("unscreened secret in display_name: %s", a.DisplayName)
		}
		if a.CheckRef == "call-1" && a.DetailRef != "" {
			t.Fatalf("unusable detail_ref should be omitted, got %q", a.DetailRef)
		}
		if a.CheckRef == "legacy-project" && (a.RunDisposition != "configured_project_check" || a.Coverage != "project_check") {
			t.Fatalf("legacy configured project check wrong disposition/coverage: %+v", a)
		}
		if a.CheckRef == "legacy-obs" && (a.RunDisposition != "observation" || a.Coverage != "undeclared") {
			t.Fatalf("legacy unbound observation wrong disposition/coverage: %+v", a)
		}
	}

	// Verify wire JSON round-trip and legacy message compatibility (reload).
	meta := api.CompletionReportMeta{
		Scope:               api.CompletionReportScopeSession,
		VerificationSummary: summary,
	}
	encoded, err := json.Marshal(meta)
	testutil.FailErr(t, "marshal completion report meta", err)
	var decoded api.CompletionReportMeta
	testutil.FailErr(t, "unmarshal completion report meta", json.Unmarshal(encoded, &decoded))
	if decoded.VerificationSummary == nil || len(decoded.VerificationSummary.Attempts) != 3 {
		t.Fatalf("verification_summary did not survive round-trip: %+v", decoded.VerificationSummary)
	}
	var legacy api.CompletionReportMeta
	testutil.FailErr(t, "unmarshal legacy completion report", json.Unmarshal([]byte(`{"scope":"session"}`), &legacy))
	if legacy.VerificationSummary != nil {
		t.Fatalf("legacy message should have nil verification_summary: %+v", legacy.VerificationSummary)
	}
}

func TestBuildVerificationSummaryThreeStoreDedupAndRunningProgram(t *testing.T) {
	base := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	// Prior-intent verified objective must not steal headline from current-intent objective.
	priorObj := makeObjectiveRow("p1", "Old turn check", "turn-0", "root", "rev-0", "exit_status", "old", "0", "verified", "")
	currObj := makeObjectiveRow("p2", "Current full gate", "turn-1", "root", "rev-1", "exit_status", "full", "0", "failed", "")
	// Progress history holds the child receipt ID ("child-exec-1").
	currObj.Verification.History = []progress.VerificationAttempt{{
		Observation: progress.VerificationObservation{
			ReceiptID: "child-exec-1",
			Objective: currObj.Verification.Objective,
			Method:    "child_exit",
			Selector:  "full",
			Observed:  "255",
			Executed:  true,
		},
		Decision: progress.VerificationDecision{ReceiptID: "child-exec-1", Status: "failed"},
	}}

	// Same command represented across all three stores (progress.History, verification_settlements, evidence.Record),
	// plus a blocked retry and a still-running bound program.
	settlements := []invocation.VerificationSettlement{
		{
			ProgramID: "prog-1", TerminalOccurrenceID: "program_settled:prog-1",
			SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-1", ObjectiveID: "p2",
			ToolCallID: "call-1", ChildReceiptID: "child-exec-1",
			RunDisposition: "exact", ExecutionState: "executed", ObservedVerdict: "failed", ObjectiveDecision: "failed",
			ExitCode: intPtr(255), AssertionSatisfied: boolPtr(false),
			SourceRevision: "rev-1", SourceRootDigest: "root", Subject: "root",
			DisplayName: "tox -e full", SettledAt: base.Add(1 * time.Minute),
		},
		{
			ProgramID: "call-blocked-2", TerminalOccurrenceID: "pre_spawn_refusal:call-blocked-2",
			SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-1", ObjectiveID: "p2",
			ToolCallID: "call-blocked-2", ChildReceiptID: "call-blocked-2",
			RunDisposition: "exact", ExecutionState: "unstarted", ObservedVerdict: "", ObjectiveDecision: "failed",
			SourceRevision: "rev-1", SourceRootDigest: "root", Subject: "root",
			RefusalCode: "CAPABILITY_REFUSED", DisplayName: "tox -e full", SettledAt: base.Add(2 * time.Minute),
		},
	}
	running := []invocation.ProgramObjectiveBinding{
		{
			ProgramID: "prog-running-3", SessionID: "sess-1", RootSessionID: "sess-1",
			ToolCallID: "call-running-3", ToolName: "command",
			RunDisposition: "exact", DisplayName: "tox -e full",
			Objective: currObj.Verification.Objective, AdmittedAt: base.Add(3 * time.Minute),
		},
	}
	records := []evidence.Record{
		{
			GateType: string(evidence.GateTypeVerify), GateVerdict: string(evidence.GateVerdictFailed),
			RecordedAt: base.Add(1 * time.Minute).Format(time.RFC3339Nano),
			Artifacts: map[string]any{
				"producer": ProducerCommand, "is_check": true, "check_id": "call-1", "program_id": "prog-1",
				"command": "tox -e full", "cwd": ".", "exit_code": 255,
				"source_revision": "rev-1", "source_root_digest": "root",
			},
		},
	}

	summary := BuildVerificationSummary(SummaryInput{
		Objectives:        []progress.Row{priorObj, currObj},
		Settlements:       settlements,
		RunningBindings:   running,
		Records:           records,
		CurrentRevision:   "rev-1",
		CurrentRootDigest: "root",
		IntentBoundary:    base,
		CurrentTurnID:     "turn-1",
	})
	if summary.RequestedCheck == nil || summary.RequestedCheck.ObjectiveID != "p2" {
		t.Fatalf("current-intent p2 should be headline over prior-intent p1: %+v", summary.RequestedCheck)
	}
	// Expect 3 unique attempts: call-1 deduplicated across all three stores, call-blocked-2, and call-running-3.
	if len(summary.Attempts) != 3 || summary.OmittedCount != 0 {
		t.Fatalf("expected 3 unique attempts (no double-counting across stores), got %d (omitted=%d): %+v", len(summary.Attempts), summary.OmittedCount, summary.Attempts)
	}
	// Pass 1: call-1 (last executed exact).
	// Pass 2: call-running-3 (latest subsequent attempt, running, no observed_verdict).
	if summary.Attempts[0].CheckRef != "call-1" || summary.Attempts[0].ToolCallID != "call-1" {
		t.Fatalf("Pass 1 should be call-1 with tool_call_id=call-1, got %+v", summary.Attempts[0])
	}
	if summary.Attempts[1].CheckRef != "call-running-3" || summary.Attempts[1].ToolCallID != "call-running-3" || summary.Attempts[1].ExecutionState != "running" || summary.Attempts[1].ObservedVerdict != "" {
		t.Fatalf("Pass 2 should be running call-running-3 with tool_call_id and omitted observed_verdict, got %+v", summary.Attempts[1])
	}

	// Verify ToolCallID is omitted when only a program_id or child_receipt_id exists
	// (never fabricating tool_call_id from program_id or child_receipt_id).
	noToolCallSummary := BuildVerificationSummary(SummaryInput{
		Objectives: []progress.Row{currObj},
		Settlements: []invocation.VerificationSettlement{{
			ProgramID: "prog-no-call", TerminalOccurrenceID: "program_settled:prog-no-call",
			SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-1", ObjectiveID: "p2",
			ToolCallID: "", ChildReceiptID: "child-only-1",
			RunDisposition: "related", ExecutionState: "executed", ObservedVerdict: "failed",
			ExitCode: intPtr(1), SourceRevision: "rev-1", SourceRootDigest: "root",
			DisplayName: "pytest tests/a.py", SettledAt: base.Add(4 * time.Minute),
		}},
		CurrentRevision:   "rev-1",
		CurrentRootDigest: "root",
		IntentBoundary:    base,
		CurrentTurnID:     "turn-1",
	})
	for _, a := range noToolCallSummary.Attempts {
		if a.ToolCallID != "" {
			t.Fatalf("expected empty tool_call_id when only program_id/child_receipt_id exists, got %+v", a)
		}
	}
}

func TestVerificationSummaryShortCircuitsWithoutVerificationData(t *testing.T) {
	if hasVerificationObjective(nil) || hasVerificationObjective([]progress.Row{{ID: "p1", Label: "plain"}}) {
		t.Fatal("expected plain progress rows to report no verification objective")
	}
	objRow := makeObjectiveRow("p1", "check", "turn-1", "root", "rev-1", "exit_status", "check", "0", "unverified", "")
	if !hasVerificationObjective([]progress.Row{objRow}) {
		t.Fatal("expected row with Verification to report true")
	}
	svc := &Service{}
	if got := svc.VerificationSummary(t.Context(), &api.Session{ID: "sess-empty"}, nil); got != nil {
		t.Fatalf("expected nil summary when no verification data exists, got %+v", got)
	}
}

func TestCurrentFailedVerificationRowIDs_PersistedSettlements(t *testing.T) {
	ctx := t.Context()
	db := testdbfixture.Open(t)
	rec := invocation.NewSQLRecorder(db).VerificationBindings()

	now := time.Now().UTC()
	baseSettlement := func(objID, rcptID string, mutate func(*invocation.VerificationSettlement)) invocation.VerificationSettlement {
		s := invocation.VerificationSettlement{
			ProgramID:            "prog-" + objID,
			TerminalOccurrenceID: "occ-" + objID,
			SessionID:            "sess-1",
			RootSessionID:        "sess-1",
			TurnID:               "turn-1",
			ObjectiveID:          objID,
			ToolCallID:           "call-" + objID,
			ChildReceiptID:       rcptID,
			RunDisposition:       "exact",
			ExecutionState:       "executed",
			ObservedVerdict:      "failed",
			ObjectiveDecision:    "failed",
			SourceRevision:       "rev-1",
			SourceRootDigest:     "root-1",
			SettledAt:            now,
		}
		if mutate != nil {
			mutate(&s)
		}
		return s
	}

	fixtures := []invocation.VerificationSettlement{
		// Positive control: exact executed failed settlement matching root, session, turn, item, and child receipt.
		baseSettlement("p2", "rcpt-1", nil),
		// Negative: another root/session.
		baseSettlement("p3", "rcpt-other", func(s *invocation.VerificationSettlement) {
			s.SessionID, s.RootSessionID = "sess-other", "sess-other"
		}),
		// Negative: provisional reconciled record without ObjectiveDecision or source revision.
		baseSettlement("p4", "rcpt-rec", func(s *invocation.VerificationSettlement) {
			s.ObjectiveDecision, s.SourceRevision, s.SourceRootDigest = "", "", ""
		}),
		// Negative: non-exact RunDisposition ("related").
		baseSettlement("p5", "rcpt-related", func(s *invocation.VerificationSettlement) {
			s.RunDisposition = "related"
		}),
		// Negative: unstarted refusal even when IDs match.
		baseSettlement("p6", "rcpt-unstarted", func(s *invocation.VerificationSettlement) {
			s.ProgramID, s.ToolCallID = "rcpt-unstarted", "rcpt-unstarted"
			s.ExecutionState, s.ObservedVerdict = "unstarted", ""
		}),
		// Negative: mismatched ChildReceiptID even when ToolCallID/ProgramID match.
		baseSettlement("p7", "rcpt-different-child", func(s *invocation.VerificationSettlement) {
			s.ProgramID, s.ToolCallID = "rcpt-outer-only", "rcpt-outer-only"
		}),
		// Negative: mismatched SessionID under shared RootSessionID (all other fields identical).
		baseSettlement("p8", "rcpt-child-1", func(s *invocation.VerificationSettlement) {
			s.SessionID = "sess-child-1"
		}),
		// Negative: mismatched TurnID under same session/root (all other fields identical).
		baseSettlement("p9", "rcpt-turn-other", func(s *invocation.VerificationSettlement) {
			s.TurnID = "turn-other"
		}),
	}
	for _, s := range fixtures {
		_, err := rec.RecordVerificationSettlement(ctx, s)
		testutil.FailErr(t, "record settlement "+s.ObjectiveID, err)
	}

	currentRev, currentRoot := "rev-1", "root-1"
	svc := New(nil, nil, nil, nil)
	svc.SetSettlementReader(rec)
	svc.SetVerificationSource(func(context.Context, string) (string, string) {
		return currentRev, currentRoot
	})

	makeRow := func(id, rcptID string) progress.Row {
		r := makeObjectiveRow(id, "Check "+id, "turn-1", "root-1", "rev-1", "exit_status", "full", "0", "failed", "")
		r.Verification.Objective.SessionID = "sess-1"
		r.Verification.Decision.ReceiptID = rcptID
		return r
	}
	snap := progress.Snapshot{Rows: []progress.Row{
		makeRow("p2", "rcpt-1"),
		makeRow("p3", "rcpt-other"),
		makeRow("p4", "rcpt-rec"),
		makeRow("p5", "rcpt-related"),
		makeRow("p6", "rcpt-unstarted"),
		makeRow("p7", "rcpt-outer-only"),
		makeRow("p8", "rcpt-child-1"),
		makeRow("p9", "rcpt-turn-other"),
	}}
	got := svc.CurrentFailedVerificationRowIDs(ctx, &api.Session{ID: "sess-1"}, snap)
	if len(got) != 1 {
		t.Fatalf("CurrentFailedVerificationRowIDs = %v, want only p2", got)
	}
	if _, ok := got["p2"]; !ok {
		t.Fatalf("expected p2 admitted, got %v", got)
	}

	// Stale source revision must exclude p2.
	currentRev, currentRoot = "rev-2", "root-2"
	if stale := svc.CurrentFailedVerificationRowIDs(ctx, &api.Session{ID: "sess-1"}, snap); len(stale) != 0 {
		t.Fatalf("stale source revision must admit 0 rows, got %v", stale)
	}

	// Missing settlement reader and settlement lookup error must both fail closed.
	currentRev, currentRoot = "rev-1", "root-1"
	svcNoSett := New(nil, nil, nil, nil)
	svcNoSett.SetVerificationSource(func(context.Context, string) (string, string) {
		return currentRev, currentRoot
	})
	if gotNoSett := svcNoSett.CurrentFailedVerificationRowIDs(ctx, &api.Session{ID: "sess-1"}, snap); len(gotNoSett) != 0 {
		t.Fatalf("missing settlement reader must fail closed, got %v", gotNoSett)
	}
	svcErrSett := New(nil, nil, nil, nil)
	svcErrSett.SetSettlementReader(failingSettlementReader{})
	svcErrSett.SetVerificationSource(func(context.Context, string) (string, string) {
		return currentRev, currentRoot
	})
	if gotErrSett := svcErrSett.CurrentFailedVerificationRowIDs(ctx, &api.Session{ID: "sess-1"}, snap); len(gotErrSett) != 0 {
		t.Fatalf("settlement lookup error must fail closed, got %v", gotErrSett)
	}

	// When no candidate pending failed source_tree row exists, avoid revision
	// and settlement lookups entirely.
	revCalls := 0
	settReader := &countingSettlementReader{}
	svcFast := New(nil, nil, nil, nil)
	svcFast.SetSettlementReader(settReader)
	svcFast.SetVerificationSource(func(context.Context, string) (string, string) {
		revCalls++
		return "rev-1", "root-1"
	})
	ordinarySnap := progress.Snapshot{Rows: []progress.Row{
		{ID: "p-open", State: progress.ProgressStatePending, Label: "Normal task"},
		{ID: "p-done", State: progress.ProgressStateDone, Label: "Finished task"},
	}}
	if got := svcFast.CurrentFailedVerificationRowIDs(ctx, &api.Session{ID: "sess-1"}, ordinarySnap); len(got) != 0 {
		t.Fatalf("ordinary snap must return 0 blocked rows, got %v", got)
	}
	if revCalls != 0 || settReader.calls != 0 {
		t.Fatalf("expected 0 revision and settlement reads when no candidate row exists, got revCalls=%d settCalls=%d", revCalls, settReader.calls)
	}
}

type failingSettlementReader struct{}

func (failingSettlementReader) ListVerificationSettlements(context.Context, string) ([]invocation.VerificationSettlement, error) {
	return nil, errors.New("settlement store unavailable")
}

type countingSettlementReader struct {
	calls int
}

func (c *countingSettlementReader) ListVerificationSettlements(context.Context, string) ([]invocation.VerificationSettlement, error) {
	c.calls++
	return nil, nil
}
