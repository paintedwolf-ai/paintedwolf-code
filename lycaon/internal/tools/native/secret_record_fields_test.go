package native

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
)

// Every field secret_list returns is a secrets column or a recorded drop.
func TestSecretListIsAccountedByRecordRelations(t *testing.T) {
	recordtest.AccountFields(t,
		[]reflect.Type{
			reflect.TypeFor[secretListResult](),
			reflect.TypeFor[secretcap.Metadata](),
		},
		recordtest.Rows{
			reflect.TypeFor[secretListResult]():   recordrelations.Secrets,
			reflect.TypeFor[secretcap.Metadata](): recordrelations.Secrets,
		},
		recordrelations.Secrets,
	)
}
