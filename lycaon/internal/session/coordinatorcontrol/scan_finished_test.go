package coordinatorcontrol

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// A finished scan tells of new findings only where a comparison found them. A
// scan without one never passes for a scan with nothing new.
func TestAFinishedScanClaimsOnlyWhatItsComparisonShows(t *testing.T) {
	complete := api.CodeScan{ID: "scan-1", Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoverageComplete, FindingsCount: 2}
	failed := api.CodeScan{ID: "scan-1", Status: api.CodeScanStatusFailed}
	partial := complete
	partial.CoverageStatus = api.ScanCoveragePartial
	for name, tc := range map[string]struct {
		scan       api.CodeScan
		compared   *ScanComparison
		compareErr error
		running    []string
		runningErr error
		want       map[string]any
	}{
		"new findings": {scan: complete, compared: &ScanComparison{New: 2, NewCritical: 1, Resolved: 3}, want: map[string]any{
			"scan_complete": true, "scan_partial": false, "scan_compared": true, "scan_new_count": 2, "scan_new_critical_count": 1, "scan_resolved_count": 3,
		}},
		"nothing new": {scan: complete, compared: &ScanComparison{}, want: map[string]any{
			"scan_complete": true, "scan_partial": false, "scan_compared": true, "scan_new_count": 0, "scan_new_critical_count": 0, "scan_resolved_count": 0,
		}},
		"nothing to compare with": {scan: complete, want: map[string]any{"scan_complete": true, "scan_partial": false}},
		"comparison unreadable":   {scan: complete, compareErr: errors.New("disk"), want: map[string]any{"scan_complete": true, "scan_partial": false}},
		"partial":                 {scan: partial, want: map[string]any{"scan_complete": true, "scan_partial": true}},
		"failed":                  {scan: failed, compared: &ScanComparison{New: 1}, want: map[string]any{}},
		"another runs":            {scan: failed, running: []string{"scan-2"}, want: map[string]any{"scans_running": []string{"scan-2"}}},
		"running unreadable":      {scan: failed, runningErr: errors.New("disk"), want: map[string]any{}},
	} {
		t.Run(name, func(t *testing.T) {
			owed := &Owed{
				CompareScan:  func(context.Context, string) (*ScanComparison, error) { return tc.compared, tc.compareErr },
				RunningScans: func(context.Context, string) ([]string, error) { return tc.running, tc.runningErr },
			}
			got := owed.ScanFinishedEnvelope(t.Context(), "session", tc.scan).Vars
			same := func(a, b any) bool {
				as, aList := a.([]string)
				bs, bList := b.([]string)
				if aList && bList {
					return len(as) == len(bs) && as[0] == bs[0]
				}
				return a == b
			}
			if !maps.EqualFunc(got, tc.want, same) {
				t.Fatalf("facts = %v, want %v", got, tc.want)
			}
		})
	}
}
