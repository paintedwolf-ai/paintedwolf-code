package board

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every field read_findings returns is a shared_findings column or a recorded drop.
func TestReadFindingsIsAccountedByRecordRelations(t *testing.T) {
	recordtest.AccountFields(t,
		[]reflect.Type{
			reflect.TypeFor[readFindingsPageResult](),
			reflect.TypeFor[api.Finding](),
		},
		recordtest.Rows{
			reflect.TypeFor[readFindingsPageResult](): recordrelations.SharedFindings,
			reflect.TypeFor[api.Finding]():            recordrelations.SharedFindings,
		},
		recordrelations.SharedFindings,
	)
}
