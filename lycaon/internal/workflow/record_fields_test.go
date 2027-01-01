package workflow

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every field the workflow catalog returns is a workflows column or a recorded drop.
func TestWorkflowCatalogIsAccountedByRecordRelations(t *testing.T) {
	recordtest.AccountFields(t,
		[]reflect.Type{reflect.TypeFor[api.WorkflowSummary](), reflect.TypeFor[api.WorkflowTemplateSummary]()},
		recordtest.Rows{
			reflect.TypeFor[api.WorkflowSummary]():         recordrelations.Workflows,
			reflect.TypeFor[api.WorkflowTemplateSummary](): recordrelations.Workflows,
		},
		recordrelations.Workflows,
	)
}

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
