package compaction

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestContextMessageRoundTripRestoresEveryField(t *testing.T) {
	t.Parallel()
	var msg api.Message
	testutil.FillFields(&msg, "row")
	got := ContextMessagesToAPI(ContextMessagesFromAPI([]api.Message{msg}), []api.Message{msg})[0]
	want := msg
	want.ModelReasoning = nil // replay state returns only for an unchanged assistant turn
	gotValue, wantValue := reflect.ValueOf(got), reflect.ValueOf(want)
	for i := range gotValue.NumField() {
		if !reflect.DeepEqual(gotValue.Field(i).Interface(), wantValue.Field(i).Interface()) {
			t.Errorf("%s was lost in the round trip", gotValue.Type().Field(i).Name)
		}
	}
}
