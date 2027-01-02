package verification

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCurrentFailedVerificationRowIDsNeedAMatchingSettlement(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	baseSettlement := func(objID, rcptID string, mutate func(*invocation.VerificationSettlement)) invocation.VerificationSettlement {
		s := invocation.VerificationSettlement{
			ProgramID:         "prog-" + objID,
			SessionID:         "sess-1",
			RootSessionID:     "sess-1",
			TurnID:            "turn-1",
			ObjectiveID:       objID,
			CheckID:           checkOf(objID),
			ToolCallID:        "call-" + objID,
			ChildReceiptID:    rcptID,
			RunDisposition:    "exact",
			ExecutionState:    "executed",
			ObservedVerdict:   "failed",
			ObjectiveDecision: "failed",
			SourceRevision:    "rev-1",
			SourceRootDigest:  "root-1",
			SettledAt:         now,
		}
		if mutate != nil {
			mutate(&s)
		}
		return s
	}

	fixtures := settlementReader{
		baseSettlement("p2", "rcpt-1", nil),
		baseSettlement("p3", "rcpt-other", func(s *invocation.VerificationSettlement) {
			s.SessionID, s.RootSessionID = "sess-other", "sess-other"
		}),
		baseSettlement("p4", "rcpt-rec", func(s *invocation.VerificationSettlement) {
			s.ObjectiveDecision, s.SourceRevision, s.SourceRootDigest = "", "", ""
		}),
		baseSettlement("p5", "rcpt-related", func(s *invocation.VerificationSettlement) {
			s.RunDisposition = "related"
		}),
		baseSettlement("p6", "rcpt-unstarted", func(s *invocation.VerificationSettlement) {
			s.ProgramID, s.ToolCallID = "rcpt-unstarted", "rcpt-unstarted"
			s.ExecutionState, s.ObservedVerdict = "unstarted", ""
		}),
		baseSettlement("p7", "rcpt-different-child", func(s *invocation.VerificationSettlement) {
			s.ProgramID, s.ToolCallID = "rcpt-outer-only", "rcpt-outer-only"
		}),
		baseSettlement("p8", "rcpt-child-1", func(s *invocation.VerificationSettlement) {
			s.SessionID = "sess-child-1"
		}),
		baseSettlement("p9", "rcpt-turn-other", func(s *invocation.VerificationSettlement) {
			s.TurnID = "turn-other"
		}),
	}

	currentRev, currentRoot := "rev-1", "root-1"
	svc := New(nil, nil, nil, nil)
	svc.SetSettlementReader(fixtures)
	svc.SetRevisionSource(func(context.Context, string) (string, string) {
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
	got, err := svc.CurrentFailedVerificationRowIDs(ctx, &api.Session{ID: "sess-1"}, snap)
	testutil.FailErr(t, "read failed rows", err)
	if len(got) != 1 {
		t.Fatalf("CurrentFailedVerificationRowIDs = %v, want only p2", got)
	}
	if _, ok := got["p2"]; !ok {
		t.Fatalf("expected p2 admitted, got %v", got)
	}

	currentRev, currentRoot = "rev-2", "root-2"
	if stale, err := svc.CurrentFailedVerificationRowIDs(ctx, &api.Session{ID: "sess-1"}, snap); err != nil || len(stale) != 0 {
		t.Fatalf("stale source revision must admit 0 rows, got %v, %v", stale, err)
	}

	currentRev, currentRoot = "rev-1", "root-1"
	svcNoSett := New(nil, nil, nil, nil)
	svcNoSett.SetRevisionSource(func(context.Context, string) (string, string) {
		return currentRev, currentRoot
	})
	if gotNoSett, err := svcNoSett.CurrentFailedVerificationRowIDs(ctx, &api.Session{ID: "sess-1"}, snap); err != nil || len(gotNoSett) != 0 {
		t.Fatalf("missing settlement reader must admit 0 rows, got %v, %v", gotNoSett, err)
	}
	svcErrSett := New(nil, nil, nil, nil)
	svcErrSett.SetSettlementReader(failingSettlementReader{})
	svcErrSett.SetRevisionSource(func(context.Context, string) (string, string) {
		return currentRev, currentRoot
	})
	if gotErrSett, err := svcErrSett.CurrentFailedVerificationRowIDs(ctx, &api.Session{ID: "sess-1"}, snap); err == nil || len(gotErrSett) != 0 {
		t.Fatalf("settlement read error must be reported, got %v, %v", gotErrSett, err)
	}

	revCalls := 0
	settReader := &countingSettlementReader{}
	svcFast := New(nil, nil, nil, nil)
	svcFast.SetSettlementReader(settReader)
	svcFast.SetRevisionSource(func(context.Context, string) (string, string) {
		revCalls++
		return "rev-1", "root-1"
	})
	ordinarySnap := progress.Snapshot{Rows: []progress.Row{
		{ID: "p-open", State: progress.ProgressStatePending, Label: "Normal task"},
		{ID: "p-done", State: progress.ProgressStateDone, Label: "Finished task"},
	}}
	if got, err := svcFast.CurrentFailedVerificationRowIDs(ctx, &api.Session{ID: "sess-1"}, ordinarySnap); err != nil || len(got) != 0 {
		t.Fatalf("ordinary snap must return 0 blocked rows, got %v, %v", got, err)
	}
	if revCalls != 0 || settReader.calls != 0 {
		t.Fatalf("expected 0 revision and settlement reads when no candidate row exists, got revCalls=%d settCalls=%d", revCalls, settReader.calls)
	}
}

type settlementReader []invocation.VerificationSettlement

func (r settlementReader) ListCheckRuns(context.Context, string) ([]invocation.ProgramObjectiveBinding, []invocation.VerificationSettlement, error) {
	return nil, r, nil
}

func (r settlementReader) ReadCheckLedger(context.Context, string) (progress.Snapshot, []invocation.ProgramObjectiveBinding, []invocation.VerificationSettlement, error) {
	return progress.Snapshot{}, nil, r, nil
}

type failingSettlementReader struct{}

func (failingSettlementReader) ListCheckRuns(context.Context, string) ([]invocation.ProgramObjectiveBinding, []invocation.VerificationSettlement, error) {
	return nil, nil, errors.New("settlement store unavailable")
}

func (failingSettlementReader) ReadCheckLedger(context.Context, string) (progress.Snapshot, []invocation.ProgramObjectiveBinding, []invocation.VerificationSettlement, error) {
	return progress.Snapshot{}, nil, nil, errors.New("settlement store unavailable")
}

type countingSettlementReader struct {
	calls int
}

func (c *countingSettlementReader) ListCheckRuns(context.Context, string) ([]invocation.ProgramObjectiveBinding, []invocation.VerificationSettlement, error) {
	c.calls++
	return nil, nil, nil
}

func (c *countingSettlementReader) ReadCheckLedger(context.Context, string) (progress.Snapshot, []invocation.ProgramObjectiveBinding, []invocation.VerificationSettlement, error) {
	c.calls++
	return progress.Snapshot{}, nil, nil, nil
}
