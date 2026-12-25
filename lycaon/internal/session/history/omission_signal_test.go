package history

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

// For every ordinal bound pair: a valid range formats to a host signal that
// never reads as recovery guidance, an invalid one formats to no signal, and
// coverageNoticeInterval reads only valid structured RequestAssembly bounds.
func TestOmissionSignalAndCoverageNoticeInterval(t *testing.T) {
	for _, from := range []int64{-1, 0, 1, 41} {
		for _, through := range []int64{from - 1, from, from + 100} {
			signal := formatOmissionSignal(from, through)
			valid := from > 0 && through >= from
			if (signal != "") != valid {
				t.Fatalf("formatOmissionSignal(%d, %d) = %q", from, through, signal)
			}
			if target, _, repair := api.ParseHostSignal(signal); valid && (repair != nil || target != "") {
				t.Fatalf("%q reads as recovery guidance: draft %q, repair %+v", signal, target, repair)
			}
			msg := api.Message{
				ID:           historyCoverageNoticeID,
				HostSignalID: signal,
				RequestAssembly: requestframe.State{
					Role:              requestframe.HistoryCoverage,
					OmittedFromOrd:    from,
					OmittedThroughOrd: through,
				},
			}
			gotFrom, gotThrough, ok := coverageNoticeInterval(msg)
			if ok != valid || (valid && (gotFrom != from || gotThrough != through)) {
				t.Fatalf("coverageNoticeInterval(%d..%d) = (%d, %d, %v)", from, through, gotFrom, gotThrough, ok)
			}
		}
	}
	// A host signal without structured RequestAssembly bounds is never parsed back.
	if _, _, ok := coverageNoticeInterval(api.Message{
		ID:           historyCoverageNoticeID,
		HostSignalID: formatOmissionSignal(1, 10),
	}); ok {
		t.Fatal("coverageNoticeInterval must not parse HostSignalID without structured RequestAssembly bounds")
	}
}
