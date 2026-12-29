package verification

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestVerificationSummaryProjectsToolCallIDOnlyForReportingSession(t *testing.T) {
	ctx := t.Context()
	sessions := storetest.New(t, testdbseed.DefaultProjectID)
	parent, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)
	child, err := sessions.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "worker"})
	testutil.FailErr(t, "create child session", err)

	m := New(sessions.Sessions, sessions.Transcript, scope.New(sessions.Sessions), nil)
	m.SetDataDir(t.TempDir())
	m.SetEvidenceStore(inspector.NewJSONLStore(inspector.DefaultEvidenceDir))

	now := time.Now().UTC()
	history := []api.Message{{ID: "turn-1", Role: api.MessageRoleUser, Content: "Verify project", CreatedAt: now.Add(-time.Second)}}

	// Unbound child-only check in shared project evidence store.
	m.RecordSourceRunEvidence(ctx, child.ID, child, ProducerCommand, tools.SourceRunCapture{
		CheckID:          "call-child-only",
		IsCheck:          true,
		Command:          "go test ./internal/child",
		Cwd:              ".",
		Verdict:          "passed",
		ExitCode:         0,
		SourceRevision:   "rev-1",
		SourceRootDigest: "root-1",
		UserIntentID:     "turn-1",
	})

	// Legacy/unowned record with empty session_id in shared project evidence store.
	legacy := evidence.Record{
		GateType:    string(evidence.GateTypeVerify),
		RunID:       parent.ID,
		Slot:        VerifySlot,
		GateVerdict: string(evidence.GateVerdictPassed),
		RecordedAt:  now.Format(time.RFC3339Nano),
		Artifacts: map[string]any{
			"check_id":           "call-legacy-unowned",
			"is_check":           true,
			"producer":           ProducerCommand,
			"command":            "go test ./internal/legacy",
			"exit_code":          0,
			"cwd":                ".",
			"source_revision":    "rev-1",
			"source_root_digest": "root-1",
			"user_intent_id":     "turn-1",
		},
	}
	testutil.FailErr(t, "append legacy evidence", m.evidenceStore.Append(ctx, m.EvidenceRootFor(parent), legacy))

	// Parent-local check in the same project evidence store.
	m.RecordSourceRunEvidence(ctx, parent.ID, parent, ProducerCommand, tools.SourceRunCapture{
		CheckID:          "call-parent-local",
		IsCheck:          true,
		Command:          "go test ./internal/parent",
		Cwd:              ".",
		Verdict:          "passed",
		ExitCode:         0,
		SourceRevision:   "rev-1",
		SourceRootDigest: "root-1",
		UserIntentID:     "turn-1",
	})

	summary := m.AssemblyVerificationSummary(ctx, parent, history)
	if summary == nil {
		t.Fatal("expected non-nil parent verification summary")
	}
	byRef := make(map[string]api.CompletionReportVerificationAttempt, len(summary.Attempts))
	for _, att := range summary.Attempts {
		byRef[att.CheckRef] = att
	}

	childAtt, ok := byRef["call-child-only"]
	if !ok {
		t.Fatalf("expected child-only check_ref to be preserved, got %+v", summary.Attempts)
	}
	if childAtt.ToolCallID != "" {
		t.Fatalf("child-only check must not project ToolCallID into parent summary, got %q", childAtt.ToolCallID)
	}

	legacyAtt, ok := byRef["call-legacy-unowned"]
	if !ok {
		t.Fatalf("expected legacy unowned check_ref to be preserved, got %+v", summary.Attempts)
	}
	if legacyAtt.ToolCallID != "" {
		t.Fatalf("unowned empty-session check must not project ToolCallID into parent summary, got %q", legacyAtt.ToolCallID)
	}

	parentAtt, ok := byRef["call-parent-local"]
	if !ok {
		t.Fatalf("expected parent-local check_ref in parent summary, got %+v", summary.Attempts)
	}
	if parentAtt.ToolCallID != "call-parent-local" {
		t.Fatalf("parent-local check ToolCallID = %q, want call-parent-local", parentAtt.ToolCallID)
	}
}

func TestBuildVerificationSummarySettlementSessionOwnership(t *testing.T) {
	base := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	summary := BuildVerificationSummary(SummaryInput{
		SessionID:         "sess-parent",
		CurrentRevision:   "rev-1",
		CurrentRootDigest: "root-1",
		IntentBoundary:    base,
		CurrentTurnID:     "turn-1",
		Settlements: []invocation.VerificationSettlement{
			{
				ProgramID: "prog-child", TerminalOccurrenceID: "occ-child",
				SessionID: "sess-child", RootSessionID: "sess-parent", TurnID: "turn-1",
				ToolCallID: "call-child", RunDisposition: "related", ExecutionState: "executed",
				ObservedVerdict: "passed", ExitCode: intPtr(0),
				SourceRevision: "rev-1", SourceRootDigest: "root-1",
				DisplayName: "child check", SettledAt: base.Add(time.Second),
			},
			{
				ProgramID: "prog-parent", TerminalOccurrenceID: "occ-parent",
				SessionID: "sess-parent", RootSessionID: "sess-parent", TurnID: "turn-1",
				ToolCallID: "call-parent", RunDisposition: "related", ExecutionState: "executed",
				ObservedVerdict: "passed", ExitCode: intPtr(0),
				SourceRevision: "rev-1", SourceRootDigest: "root-1",
				DisplayName: "parent check", SettledAt: base.Add(2 * time.Second),
			},
		},
	})
	if summary == nil {
		t.Fatal("expected non-nil summary")
	}
	byRef := make(map[string]api.CompletionReportVerificationAttempt, len(summary.Attempts))
	for _, att := range summary.Attempts {
		byRef[att.CheckRef] = att
	}
	if att, ok := byRef["call-child"]; !ok || att.ToolCallID != "" {
		t.Fatalf("child settlement = %+v, want preserved CheckRef and empty ToolCallID", att)
	}
	if att, ok := byRef["call-parent"]; !ok || att.ToolCallID != "call-parent" {
		t.Fatalf("parent settlement = %+v, want preserved CheckRef and ToolCallID call-parent", att)
	}
}

func TestBuildVerificationSummaryLegacyNoSessionInputPreservesToolCallID(t *testing.T) {
	base := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	summary := BuildVerificationSummary(SummaryInput{
		CurrentRevision:   "rev-1",
		CurrentRootDigest: "root-1",
		IntentBoundary:    base,
		CurrentTurnID:     "turn-1",
		Records: []evidence.Record{{
			GateType:    string(evidence.GateTypeVerify),
			RunID:       "sess-legacy",
			Slot:        VerifySlot,
			GateVerdict: string(evidence.GateVerdictPassed),
			RecordedAt:  base.Add(time.Second).Format(time.RFC3339Nano),
			Artifacts: map[string]any{
				"check_id":           "call-legacy-direct",
				"is_check":           true,
				"producer":           ProducerCommand,
				"command":            "go test ./...",
				"exit_code":          0,
				"cwd":                ".",
				"source_revision":    "rev-1",
				"source_root_digest": "root-1",
				"user_intent_id":     "turn-1",
			},
		}},
	})
	if summary == nil || len(summary.Attempts) != 1 {
		t.Fatalf("expected 1 attempt, got %+v", summary)
	}
	if summary.Attempts[0].CheckRef != "call-legacy-direct" || summary.Attempts[0].ToolCallID != "call-legacy-direct" {
		t.Fatalf("legacy no-session input attempt = %+v", summary.Attempts[0])
	}
}
