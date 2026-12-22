package workflow

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
)

// Every field the workflow scan accounting reader states is a column of
// scan_accounting or a recorded drop.
func TestScanAccountingResultIsAccountedByRecordRelations(t *testing.T) {
	recordtest.AccountFields(t, []reflect.Type{reflect.TypeFor[InventoryAccountingResult]()},
		recordtest.Rows{
			reflect.TypeFor[InventoryAccountingResult](): recordrelations.ScanAccounting,
			reflect.TypeFor[InventoryAccountRow]():       recordrelations.ScanAccounting,
		},
		recordrelations.ScanAccounting)
}
