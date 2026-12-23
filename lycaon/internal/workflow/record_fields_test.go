package workflow

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every field workflow_catalog_summaries returns is a workflows column or a recorded drop.
func TestWorkflowCatalogSummariesIsAccountedByRecordRelations(t *testing.T) {
	recordtest.AccountFields(t,
		[]reflect.Type{
			reflect.TypeFor[workflowCatalogSummariesResult](),
			reflect.TypeFor[api.WorkflowSummary](),
			reflect.TypeFor[api.WorkflowTemplateSummary](),
		},
		recordtest.Rows{
			reflect.TypeFor[workflowCatalogSummariesResult](): recordrelations.Workflows,
			reflect.TypeFor[api.WorkflowSummary]():            recordrelations.Workflows,
			reflect.TypeFor[api.WorkflowTemplateSummary]():    recordrelations.Workflows,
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
