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
				target, _, repair := api.ParseHostSignal(signal)
				if target != draft {
					t.Fatalf("%q: draft target = %q, want %q", signal, target, draft)
				}
				if repair == nil || repair.Code != code {
					t.Fatalf("%q: repair = %+v, want code %q", signal, repair, code)
				}
				if (repair.Subject == nil) != (subject == nil) ||
					(subject != nil && *repair.Subject != *subject) {
					t.Fatalf("%q: subject = %+v, want %+v", signal, repair.Subject, subject)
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
		_, inner, repair := api.ParseHostSignal(signal)
		row := hostGuidanceRow(signal)
		if repair != nil || inner != api.HostSignalPolicyFeedback || api.IsActiveRepair(row) || api.DraftRecoveryTarget(row) != draft {
			t.Fatalf("%q: non-repair signal parsed as signal %q, repair %+v", signal, inner, repair)
		}
	}
}

func hostGuidanceRow(signal string) api.Message {
	return api.Message{
		Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem,
		Visibility: api.MessageVisibilityInternal, Kind: api.MessageKindCoordinatorGuidance, HostSignalID: signal,
	}
}
