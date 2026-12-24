package cadence

import (
	"testing"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A change whose scan was interrupted is scanned again without another change,
// in the same process or the next. A scan that failed by itself or that a
// person stopped is not repeated.
func TestInterruptedScanLeavesItsChangeDue(t *testing.T) {
	for code, tc := range map[string]struct {
		status api.CodeScanStatus
		again  bool
	}{
		scanbase.FailureInterrupted:     {api.CodeScanStatusCanceled, true},
		scanbase.FailureLeaseExpired:    {api.CodeScanStatusFailed, true},
		scanbase.FailureSelectionUnread: {api.CodeScanStatusFailed, true},
		scanbase.FailureCanceled:        {api.CodeScanStatusCanceled, false},
		scanbase.FailurePreempted:       {api.CodeScanStatusCanceled, false},
		scanbase.FailureEngine:          {api.CodeScanStatusFailed, false},
		scanbase.FailureTimeout:         {api.CodeScanStatusTimedOut, false},
	} {
		for where, restart := range map[string]bool{"same process": false, "next process": true} {
			t.Run(code+"/"+where, func(t *testing.T) {
				clock := newTestClock()
				cadence, store := newTestCadence(t, clock)
				dir := t.TempDir()
				testutil.FailErr(t, "attach", cadence.BaselineRoot(t.Context(), dir))
				canonical, err := scanbase.CanonicalPath(dir)
				testutil.FailErr(t, "canonical root", err)
				seedNonEmptyProject(t, dir)
				testutil.FailErr(t, "note change", noteCadenceWrites(t.Context(), cadence, dir, []string{"main.go"}))
				clock.Advance(time.Minute)
				cadence.Tick(t.Context())
				scanners, err := store.Series.ScannerIDsForPath(t.Context(), dir)
				testutil.FailErr(t, "read scanners", err)
				requireScannedBy(t, store, canonical, "main.go", scanners)

				ended := endOpenScansFor(t, store, tc.status, code)
				if restart {
					cadence, store = restartCadence(t, cadence, store)
				} else {
					for _, scan := range ended {
						cadence.OnTerminal(t.Context(), scan)
					}
				}
				clock.Advance(time.Hour)
				cadence.Tick(t.Context())
				want := scanners
				if tc.again {
					want = append(append([]string(nil), scanners...), scanners...)
				}
				requireScannedBy(t, store, canonical, "main.go", want)
			})
		}
	}
}
