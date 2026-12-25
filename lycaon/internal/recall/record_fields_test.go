package recall_test

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
)

// Every field a recall answer states is a column of the session record
// relations or a recorded drop.
func TestRecallResultIsAccountedByRecordRelations(t *testing.T) {
	recordtest.AccountFields(t, []reflect.Type{reflect.TypeFor[recall.Result]()},
		recordtest.Rows{reflect.TypeFor[recall.HistoryEntry](): recordrelations.Messages, reflect.TypeFor[recall.Hit](): recordrelations.Observations},
		recordrelations.Messages, recordrelations.MessageParts, recordrelations.Observations, recordrelations.ObservationLines)
}
