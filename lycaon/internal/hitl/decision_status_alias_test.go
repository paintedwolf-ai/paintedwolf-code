package hitl

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDecisionStatusAliasesAPICheckpointStatus(t *testing.T) {
	if reflect.TypeFor[DecisionStatus]() != reflect.TypeFor[api.CheckpointStatus]() {
		t.Fatalf("DecisionStatus type %v != api.CheckpointStatus %v",
			reflect.TypeFor[DecisionStatus](), reflect.TypeFor[api.CheckpointStatus]())
	}

	for _, status := range api.AllCheckpointStatusValues() {
		var boxed any = DecisionStatus(status)
		got, ok := boxed.(api.CheckpointStatus)
		if !ok || got != status {
			t.Fatalf("type-switch/assertion for %q: ok=%v got=%q", status, ok, got)
		}

		rawAlias, err := json.Marshal(DecisionStatus(status))
		if err != nil {
			t.Fatalf("marshal DecisionStatus(%q): %v", status, err)
		}
		rawAPI, err := json.Marshal(status)
		if err != nil {
			t.Fatalf("marshal api.CheckpointStatus(%q): %v", status, err)
		}
		if string(rawAlias) != string(rawAPI) {
			t.Fatalf("json mismatch for %q: alias=%s api=%s", status, rawAlias, rawAPI)
		}

		var roundTrip DecisionStatus
		if err := json.Unmarshal(rawAPI, &roundTrip); err != nil {
			t.Fatalf("unmarshal into DecisionStatus(%q): %v", status, err)
		}
		if roundTrip != status {
			t.Fatalf("unmarshal round-trip %q != %q", roundTrip, status)
		}
	}
}

func TestApprovalRecordInputOutcomesByDecisionStatus(t *testing.T) {
	row := StoredCheckpoint{
		ID:        "cp-1",
		SessionID: "s-1",
		Kind:      api.CheckpointKindToolApproval,
		ToolName:  "command",
	}
	cases := []struct {
		status     DecisionStatus
		wantOut    string
		wantReject string
	}{
		{DecisionStatusApproved, authzledger.OutcomeAllowed, ""},
		{DecisionStatusRejected, authzledger.OutcomeDenied, policycode.ApprovalDenied.String()},
		{DecisionStatusExpired, authzledger.OutcomeDenied, policycode.ApprovalExpired.String()},
		{DecisionStatusCanceled, authzledger.OutcomeDenied, policycode.ApprovalCanceled.String()},
		{DecisionStatusPending, authzledger.OutcomeDenied, policycode.ApprovalDenied.String()},
		{DecisionStatus("__unknown__"), authzledger.OutcomeDenied, policycode.ApprovalDenied.String()},
	}
	for _, tc := range cases {
		rec := approvalRecordInput(row, tc.status)
		if rec.Outcome != tc.wantOut || rec.RejectCode != tc.wantReject {
			t.Errorf("status=%q: got outcome=%q reject=%q, want outcome=%q reject=%q",
				tc.status, rec.Outcome, rec.RejectCode, tc.wantOut, tc.wantReject)
		}
	}
}
