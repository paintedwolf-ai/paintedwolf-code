package api_test

import (
	"maps"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every registered guidance code × subject × draft binding formats to a host
// signal that parses back to the same facts, and the row readers agree.
func TestHostSignalRoundTripsEveryRegisteredCode(t *testing.T) {
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load guidance codes", err)
	codes := slices.Sorted(maps.Keys(hints.HintCodes))
	if len(codes) == 0 {
		t.Fatal("no registered guidance codes")
	}
	subjects := []*api.FeedbackSubject{nil, {Kind: "kind", ID: "id"}, {Kind: "kind", ID: "id:with:separators"}}
	drafts := []string{"", "6f1c1f0e-1d7b-4b7e-9d3c-3c2d8f0a9b21"}
	for _, code := range codes {
		for _, subject := range subjects {
			for _, draft := range drafts {
				signal := api.DraftRecoverySignal(draft, api.RepairSignal(api.ToolFeedback{Code: code, Subject: subject}))
				parsed := api.ParseHostSignal(signal)
				if parsed.DraftTarget != draft {
					t.Fatalf("%q: draft target = %q, want %q", signal, parsed.DraftTarget, draft)
				}
				if parsed.Repair == nil || parsed.Repair.Code != code {
					t.Fatalf("%q: repair = %+v, want code %q", signal, parsed.Repair, code)
				}
				if (parsed.Repair.Subject == nil) != (subject == nil) ||
					(subject != nil && *parsed.Repair.Subject != *subject) {
					t.Fatalf("%q: subject = %+v, want %+v", signal, parsed.Repair.Subject, subject)
				}
				row := hostGuidanceRow(signal)
				if !api.IsActiveRepair(row) || api.DraftRecoveryTarget(row) != draft {
					t.Fatalf("%q: active repair = %v, draft target = %q", signal, api.IsActiveRepair(row), api.DraftRecoveryTarget(row))
				}
				row.DraftStatus = api.DraftStatusWithdrawn
				if api.IsActiveRepair(row) {
					t.Fatalf("%q: withdrawn guidance is still an active repair", signal)
				}
			}
		}
	}
	for _, draft := range drafts {
		signal := api.DraftRecoverySignal(draft, api.HostSignalPolicyFeedback)
		parsed := api.ParseHostSignal(signal)
		row := hostGuidanceRow(signal)
		if parsed.Repair != nil || parsed.Signal != api.HostSignalPolicyFeedback || api.IsActiveRepair(row) || api.DraftRecoveryTarget(row) != draft {
			t.Fatalf("%q: non-repair signal parsed as %+v", signal, parsed)
		}
	}
}

func hostGuidanceRow(signal string) api.Message {
	return api.Message{
		Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem,
		Visibility: api.MessageVisibilityInternal, Kind: api.MessageKindCoordinatorGuidance, HostSignalID: signal,
	}
}
