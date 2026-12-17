package toolapi

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every field the scan list, summary and comparison readers state is a column
// of the scan relations they feed or a recorded drop.
func TestScanResultsAreAccountedByRecordRelations(t *testing.T) {
	recordtest.AccountFields(t, []reflect.Type{reflect.TypeFor[ListScansResponse](), reflect.TypeFor[api.CodeScan](), reflect.TypeFor[ScanPackToolResult](), reflect.TypeFor[scan.Comparison]()},
		recordrelations.ScanRuns, recordrelations.ScanTotals, recordrelations.ScanTotalsForPass, recordrelations.ScanComparison)
}
