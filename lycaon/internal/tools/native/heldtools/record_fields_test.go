package heldtools

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
)

// Every field a held call result states is a held_calls column or a recorded drop.
func TestHeldResultIsAccountedByRecordRelations(t *testing.T) {
	recordtest.AccountFields(t, []reflect.Type{reflect.TypeFor[resultPayload]()},
		recordtest.Rows{reflect.TypeFor[resultPayload](): recordrelations.HeldCalls}, recordrelations.HeldCalls)
}
