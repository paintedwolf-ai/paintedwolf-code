package hitl

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCheckpointStatusWireAndLifecycleAgreement(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, status := range api.AllCheckpointStatusValues() {
		row := StoredCheckpoint{
			ID:        "cp-" + string(status),
			SessionID: "s-1",
			Kind:      api.CheckpointKindToolApproval,
			Status:    status,
			ToolName:  "command",
			CreatedAt: now,
		}

		ev := StoredCheckpointToEvent(row)
		if ev.Status != status {
			t.Fatalf("StoredCheckpointToEvent(%q).Status = %q", status, ev.Status)
		}

		raw, err := json.Marshal(ev)
		if err != nil {
			t.Fatalf("marshal event(%q): %v", status, err)
		}
		var decoded api.CheckpointEvent
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal event(%q): %v", status, err)
		}
		if decoded.Status != status {
			t.Fatalf("wire round-trip(%q) = %q", status, decoded.Status)
		}

		meta := checkpointDecisionMeta(row, status)
		if meta.Status != status {
			t.Fatalf("checkpointDecisionMeta(%q).Status = %q", status, meta.Status)
		}
	}
}

func TestApprovalRecordInputOutcomesByCheckpointStatus(t *testing.T) {
	row := StoredCheckpoint{
		ID:        "cp-1",
		SessionID: "s-1",
		Kind:      api.CheckpointKindToolApproval,
		ToolName:  "command",
	}
	cases := []struct {
		status     api.CheckpointStatus
		wantOut    string
		wantReject string
	}{
		{api.CheckpointStatusApproved, authzledger.OutcomeAllowed, ""},
		{api.CheckpointStatusRejected, authzledger.OutcomeDenied, policycode.ApprovalDenied.String()},
		{api.CheckpointStatusExpired, authzledger.OutcomeDenied, policycode.ApprovalExpired.String()},
		{api.CheckpointStatusCanceled, authzledger.OutcomeDenied, policycode.ApprovalCanceled.String()},
		{api.CheckpointStatusPending, authzledger.OutcomeDenied, policycode.ApprovalDenied.String()},
		{api.CheckpointStatus("__unknown__"), authzledger.OutcomeDenied, policycode.ApprovalDenied.String()},
	}
	for _, tc := range cases {
		rec := approvalRecordInput(row, tc.status)
		if rec.Outcome != tc.wantOut || rec.RejectCode != tc.wantReject {
			t.Errorf("status=%q: got outcome=%q reject=%q, want outcome=%q reject=%q",
				tc.status, rec.Outcome, rec.RejectCode, tc.wantOut, tc.wantReject)
		}
	}
}

func TestDecisionStatusFromResult(t *testing.T) {
	if got := decisionStatusFromResult(DecisionResult{Approved: true}); got != api.CheckpointStatusApproved {
		t.Fatalf("Approved=true: got %q, want %q", got, api.CheckpointStatusApproved)
	}
	if got := decisionStatusFromResult(DecisionResult{Approved: false}); got != api.CheckpointStatusRejected {
		t.Fatalf("Approved=false: got %q, want %q", got, api.CheckpointStatusRejected)
	}
}
