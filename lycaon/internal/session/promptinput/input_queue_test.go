package promptinput

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRidesQueueRefusesEveryFieldTheDraftDrops(t *testing.T) {
	inputType := reflect.TypeFor[Input]()
	for i := range inputType.NumField() {
		name := inputType.Field(i).Name
		in := Input{Text: "draft"}
		testutil.FillFields(reflect.ValueOf(&in).Elem().Field(i).Addr().Interface(), "set")
		located := in.SourceContext != nil && len(in.SourceContext.Locations) > 0
		if got, want := in.RidesQueue(), draftFields.Has(name) && !located; got != want {
			t.Errorf("setting %s: rides queue = %v, want %v", name, got, want)
		}
	}
	if (Input{Text: " \n"}).RidesQueue() {
		t.Error("an input without text rode the queue")
	}
}
