package records_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
)

// Whatever part of a scan is damaged, the list names that scan as unreadable
// and keeps the others. A scan whose result is sound stays in the list.
func TestADamagedScanLeavesTheOthersReadable(t *testing.T) {
	for part, tc := range map[string]struct{ damage, scans string }{
		"runtime":      {`UPDATE code_scans SET runtime_json = '[]' WHERE id = 'scan-0'`, "scan-0,scan-1"},
		"end time":     {`UPDATE code_scans SET completed_at = 'damaged' WHERE id = 'scan-0'`, "scan-0,scan-1"},
		"result":       {`UPDATE code_scans SET result_json = '[]' WHERE id = 'scan-0'`, "scan-1"},
		"target files": {`UPDATE scan_run_facts SET target_paths_json = '{}' WHERE scan_id = 'scan-0'`, "scan-1"},
	} {
		t.Run(part, func(t *testing.T) {
			store, scope := upgradedPassStore(t, earlierPass)
			_, err := store.DB().ExecContext(t.Context(), tc.damage)
			testutil.FailErr(t, "damage scan", err)
			prov := &scanrecords.Provider{Coordinator: scanbase.NewCoordinator(store, nil, nil), Passes: store.FullPasses}
			readers := &recordrelations.Readers{}
			prov.BindRoot(readers, scope, "session")
			out, res, err := recordtest.Query(t.Context(), readers, false, "SELECT group_concat(scan_id) FROM (SELECT scan_id FROM scan_runs ORDER BY scan_id)")
			testutil.FailErr(t, "list scans", err)
			if strings.TrimSpace(out) != tc.scans {
				t.Errorf("scans = %q, want %q", out, tc.scans)
			}
			named := func(gap recordrelations.CoverageEntry) bool {
				return gap.Reason == recordrelations.ReasonUnreadable && gap.Subject == "scan-0"
			}
			if !slices.ContainsFunc(res.Coverage, named) {
				t.Errorf("gaps = %+v, want the damaged scan named", res.Coverage)
			}
			for _, relation := range []string{"scan_findings", "scan_coverage"} {
				_, res, err := recordtest.Query(t.Context(), readers, false, "SELECT count(*) FROM "+relation)
				testutil.FailErr(t, "read "+relation, err)
				if !slices.ContainsFunc(res.Coverage, named) {
					t.Errorf("gaps of %s = %+v, want the damaged scan named", relation, res.Coverage)
				}
			}
		})
	}
}
