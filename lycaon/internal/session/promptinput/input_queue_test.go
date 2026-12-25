package promptinput

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRidesQueueRefusesEveryFieldTheDraftDrops(t *testing.T) {
	inputType := reflect.TypeFor[Input]()
	for i := range inputType.NumField() {
		name := inputType.Field(i).Name
		in := Input{TurnKind: turnkind.User, Text: "draft"}
		if name == "TurnKind" {
			// Setting a non-user TurnKind keeps the input off the draft queue.
			kinds := []turnkind.Kind{"", "invalid"}
			for _, fact := range turnkind.Facts() {
				kinds = append(kinds, fact.Kind)
			}
			for _, kind := range kinds {
				in.TurnKind = kind
				if got, want := in.RidesQueue(), kind == turnkind.User; got != want {
					t.Errorf("TurnKind %q: rides queue = %v, want %v", kind, got, want)
				}
			}
			continue
		}
		testutil.FillFields(reflect.ValueOf(&in).Elem().Field(i).Addr().Interface(), "set")
		located := in.SourceContext != nil && len(in.SourceContext.Locations) > 0
		if got, want := in.RidesQueue(), draftFields.Has(name) && !located; got != want {
			t.Errorf("setting %s: rides queue = %v, want %v", name, got, want)
		}
	}
	if (Input{TurnKind: turnkind.User, Text: " \n"}).RidesQueue() {
		t.Error("an input without text rode the queue")
	}
}
