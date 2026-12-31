package toolapi

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every field the scan list, query, summary and comparison readers state is a
// column of the scan relations they feed or a recorded drop.
func TestScanResultsAreAccountedByRecordRelations(t *testing.T) {
	recordtest.AccountFields(t, []reflect.Type{
		reflect.TypeFor[ListScansResponse](),
		reflect.TypeFor[api.CodeScan](),
		reflect.TypeFor[api.ScanQueryResponse](),
		reflect.TypeFor[ScanGroupsQueryResult](),
		reflect.TypeFor[ScanCoverageQueryResult](),
		reflect.TypeFor[ScanPackToolResult](),
		reflect.TypeFor[scan.Comparison](),
	},
		recordtest.Rows{
			reflect.TypeFor[api.CodeScan]():              recordrelations.ScanRuns,
			reflect.TypeFor[api.ScanRunClock]():          recordrelations.ScanRuns,
			reflect.TypeFor[api.ScanExecutionEvidence](): recordrelations.ScanRuns,
			reflect.TypeFor[api.ScanFindingCounts]():     recordrelations.ScanRuns,
			reflect.TypeFor[api.ScanQueryResponse]():     recordrelations.ScanFindings,
			reflect.TypeFor[api.SecurityFinding]():       recordrelations.ScanFindings,
			reflect.TypeFor[ScanGroupsQueryResult]():     recordrelations.ScanGroups,
			reflect.TypeFor[scanfindings.FindingGroup](): recordrelations.ScanGroups,
			reflect.TypeFor[ScanCoverageQueryResult]():   recordrelations.ScanCoverage,
			reflect.TypeFor[CoverageLocation]():          recordrelations.ScanCoverage,
			reflect.TypeFor[ScanPackPerScan]():           recordrelations.ScanTotals,
			reflect.TypeFor[ScanPackToolResult]():        recordrelations.ScanTotalsForPass,
			reflect.TypeFor[scan.Comparison]():           recordrelations.ScanComparison,
		},
		recordrelations.ScanRuns,
		recordrelations.ScanFindings,
		recordrelations.ScanGroups,
		recordrelations.ScanCoverage,
		recordrelations.ScanTotals,
		recordrelations.ScanTotalsForPass,
		recordrelations.ScanComparison)
}
