package pythonevidence

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
)

type failingStepSink struct {
	execCalls       int
	failCompletion  bool
	failAdmission   bool
	failPublication bool
}

func (s *failingStepSink) PersistExecution(_ context.Context, _ ExecutionRecord) error {
	s.execCalls++
	if s.failCompletion && s.execCalls >= 2 {
		return errors.New("completion write failed")
	}
	return nil
}

func (s *failingStepSink) PersistAdmission(_ context.Context, _ LedgerAdmission) error {
	if s.failAdmission {
		return errors.New("admission write failed")
	}
	return nil
}

func (s *failingStepSink) PersistHTTP(_ context.Context, _ LedgerHTTP) error { return nil }

func (s *failingStepSink) PersistPublication(_ context.Context, _ LedgerPublication) error {
	if s.failPublication {
		return errors.New("publication write failed")
	}
	return nil
}

func TestExecutionLedgerReportsPersistenceFailuresWhilePreservingOutcome(t *testing.T) {
	t.Parallel()

	baseExec := ExecutionRecord{
		ExecutionID: "exec-persist-1",
		CallID:      "call-1",
		SessionID:   "sess-1",
		Actor:       "agent",
		View:        "workspace",
	}

	t.Run("completion save failure", func(t *testing.T) {
		t.Parallel()
		sink := &failingStepSink{failCompletion: true}
		ledger, err := NewProductionExecutionLedger(t.Context(), baseExec, TestSecretScreener{}, sink, nil)
		if err != nil {
			t.Fatalf("NewProductionExecutionLedger: %v", err)
		}
		err = ledger.RecordCompletion(true, 0, nil)
		if err == nil || !strings.Contains(err.Error(), "completion write failed") {
			t.Fatalf("RecordCompletion err = %v, want completion write failed", err)
		}
		exec := ledger.Execution()
		if !exec.CleanCompletion || exec.ExitCode != 0 || exec.CompletedAt.IsZero() {
			t.Fatalf("in-memory execution outcome lost on save failure: %+v", exec)
		}
	})

	t.Run("admission save failure", func(t *testing.T) {
		t.Parallel()
		sink := &failingStepSink{failAdmission: true}
		ledger, err := NewProductionExecutionLedger(t.Context(), baseExec, TestSecretScreener{}, sink, nil)
		if err != nil {
			t.Fatalf("NewProductionExecutionLedger: %v", err)
		}
		err = ledger.RecordAdmission(pythonadmission.AdmissionRecord{
			ExecutionID: "exec-persist-1",
			OperationID: "op-1",
		}, "call-1", nil)
		if err == nil || !strings.Contains(err.Error(), "admission write failed") {
			t.Fatalf("RecordAdmission err = %v, want admission write failed", err)
		}
		if got := len(ledger.Admissions()); got != 1 {
			t.Fatalf("in-memory admissions = %d, want 1", got)
		}
	})

	t.Run("publication save failure", func(t *testing.T) {
		t.Parallel()
		sink := &failingStepSink{failPublication: true}
		ledger, err := NewProductionExecutionLedger(t.Context(), baseExec, TestSecretScreener{}, sink, nil)
		if err != nil {
			t.Fatalf("NewProductionExecutionLedger: %v", err)
		}
		err = ledger.RecordPublication(
			pythondocuments.PublicationRecord{ExecutionID: "exec-persist-1", OperationID: "op-2"},
			"call-1",
			"pub-1",
			AttributionPythonWorkspacePublication,
			nil,
			nil,
		)
		if err == nil || !strings.Contains(err.Error(), "publication write failed") {
			t.Fatalf("RecordPublication err = %v, want publication write failed", err)
		}
		if got := len(ledger.Publications()); got != 1 {
			t.Fatalf("in-memory publications = %d, want 1", got)
		}
	})
}
