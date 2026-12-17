package survey

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/internal/tools/surveyreceipt"
)

// Every field a source history answer states, in every mode and with its
// attached receipt, is a source ledger column or a recorded drop.
func TestSourceHistoryIsAccountedByRecordRelations(t *testing.T) {
	recordtest.AccountFields(t, []reflect.Type{reflect.TypeFor[sourceHistoryResponse](), reflect.TypeFor[surveyreceipt.Receipt]()},
		recordrelations.SourceFiles, recordrelations.SourceChanges, recordrelations.SourceLines, recordrelations.SourceDiff)
}
