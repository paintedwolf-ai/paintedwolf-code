package history

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// For every ordinal bound pair: a valid range formats to a signal that parses
// back to the same range, an invalid one formats to no signal, and no other
// host signal grammar reads as an omission or the reverse.
func TestOmissionSignalRoundTrip(t *testing.T) {
	for _, from := range []int64{-1, 0, 1, 41} {
		for _, through := range []int64{from - 1, from, from + 100} {
			signal := formatOmissionSignal(from, through)
			valid := from > 0 && through >= from
			if (signal != "") != valid {
				t.Fatalf("formatOmissionSignal(%d, %d) = %q", from, through, signal)
			}
			gotFrom, gotThrough, ok := parseOmissionSignal(signal)
			if ok != valid || (valid && (gotFrom != from || gotThrough != through)) {
				t.Fatalf("%q parsed to (%d, %d, %v)", signal, gotFrom, gotThrough, ok)
			}
			if target, _, repair := api.ParseHostSignal(signal); valid && (repair != nil || target != "") {
				t.Fatalf("%q reads as recovery guidance: draft %q, repair %+v", signal, target, repair)
			}
		}
	}
	for _, other := range []string{
		api.HostSignalPolicyFeedback,
		api.RepairSignal(api.ToolFeedback{Code: "CODE", Subject: &api.FeedbackSubject{Kind: "kind", ID: "1:2"}}),
		api.DraftRecoverySignal("draft", api.RepairSignal(api.ToolFeedback{Code: "CODE"})),
	} {
		if _, _, ok := parseOmissionSignal(other); ok {
			t.Fatalf("%q reads as an omission signal", other)
		}
	}
}
