package api_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

const walkerMark = "walker-mark"

// markScreen rewrites the mark wherever it appears and records each path.
type markScreen struct{ paths []string }

func (s *markScreen) Text(field api.TextField, value string) string {
	s.paths = append(s.paths, field.Path)
	return strings.ReplaceAll(value, walkerMark, "screened")
}

func (s *markScreen) Whole(path string, values []string) bool {
	s.paths = append(s.paths, path)
	return slices.ContainsFunc(values, func(v string) bool { return strings.Contains(v, walkerMark) })
}

func filledMessage(text string) api.Message {
	var msg api.Message
	testutil.FillFields(&msg, text)
	return msg
}

func TestMapTextScreensEveryStringOfAMessage(t *testing.T) {
	msg := filledMessage(walkerMark)
	before := testutil.FindText(msg, walkerMark)
	screen := &markScreen{}
	out := api.MapText(msg, "", screen)
	if left := testutil.FindText(out, walkerMark); len(left) > 0 {
		t.Fatalf("unscreened fields: %v", left)
	}
	if after := testutil.FindText(msg, walkerMark); !slices.Equal(before, after) {
		t.Fatalf("the walk changed its input: %d fields marked, then %d", len(before), len(after))
	}
	if len(slices.Compact(slices.Sorted(slices.Values(screen.paths)))) != len(screen.paths) {
		t.Fatal("two values were reported at one path")
	}
}

func TestMapTextSharesWhatTheScreenKeeps(t *testing.T) {
	msg := filledMessage(walkerMark)
	out := api.MapText(msg, "", keepScreen{})
	if !reflect.DeepEqual(out, msg) || out.ToolResult != msg.ToolResult || out.ModelReasoning != msg.ModelReasoning {
		t.Fatal("a screen that rewrites nothing produced a copy")
	}
}

type keepScreen struct{}

func (keepScreen) Text(_ api.TextField, value string) string { return value }
func (keepScreen) Whole(string, []string) bool               { return false }

// objectScreen replaces each decoded object before its strings are screened.
type objectScreen struct {
	markScreen
	objects []string
}

func (s *objectScreen) Object(path string, value map[string]any) map[string]any {
	s.objects = append(s.objects, path)
	return map[string]any{"from-object": value[walkerMark]}
}

func TestMapTextHandsEachOutermostObjectToTheScreen(t *testing.T) {
	screen := &objectScreen{}
	out := api.MapText(filledMessage(walkerMark), "", screen)
	if len(screen.objects) == 0 || len(testutil.FindText(out, "from-object")) != len(screen.objects) {
		t.Fatalf("objects %v were not all replaced", screen.objects)
	}
	for _, outer := range screen.objects {
		for _, inner := range screen.objects {
			if strings.HasPrefix(inner, outer+".") {
				t.Fatalf("%s was screened again inside %s", inner, outer)
			}
		}
	}
	if left := testutil.FindText(out, walkerMark); len(left) > 0 {
		t.Fatalf("unscreened fields: %v", left)
	}
}

func TestMapTextDropsEveryLocationTheScreenRewrites(t *testing.T) {
	var kept, marked api.NavigationTarget
	testutil.FillFields(&kept, "kept")
	testutil.FillFields(&marked, walkerMark)
	for i := range 2 {
		locations := []api.NavigationTarget{kept, kept}
		locations[i] = marked
		out := api.MapText(api.SourceContext{Locations: locations}, "source_context", &markScreen{})
		if len(out.Locations) != 1 || !reflect.DeepEqual(out.Locations[0], kept) || !out.Truncated {
			t.Fatalf("location %d: got %+v", i, out)
		}
	}
}

func messageFields() []reflect.StructField {
	return slices.Collect(func(yield func(reflect.StructField) bool) {
		t := reflect.TypeFor[api.Message]()
		for i := range t.NumField() {
			if !yield(t.Field(i)) {
				return
			}
		}
	})
}

func fieldOf(msg api.Message, name string) any {
	return reflect.ValueOf(msg).FieldByName(name).Interface()
}

func TestMergeMessagePatchTakesEveryFieldThePatchSets(t *testing.T) {
	existing := api.Message{}
	patch := filledMessage("patch")
	merged := api.MergeMessagePatch(existing, patch)
	for _, field := range messageFields() {
		want := patch
		if api.PatchKeeps.Has(field.Name) {
			want = existing
		}
		if !reflect.DeepEqual(fieldOf(merged, field.Name), fieldOf(want, field.Name)) {
			t.Errorf("%s was not merged by its rule", field.Name)
		}
	}
}

func TestMergeMessagePatchKeepsEveryFieldThePatchLeavesEmpty(t *testing.T) {
	existing := filledMessage("stored")
	patch := api.Message{}
	merged := api.MergeMessagePatch(existing, patch)
	for _, field := range messageFields() {
		want := existing
		if api.PatchReplaces.Has(field.Name) {
			want = patch
		}
		if !reflect.DeepEqual(fieldOf(merged, field.Name), fieldOf(want, field.Name)) {
			t.Errorf("%s was not kept by its rule", field.Name)
		}
	}
}

func TestRehydrateRestoresEveryFieldAProjectionDrops(t *testing.T) {
	canonical := filledMessage("canonical")
	projected := api.Message{ID: canonical.ID}
	got := api.RehydrateTranscriptProjectionFields(projected, canonical)
	for _, field := range messageFields() {
		want := canonical
		if api.RehydrateKeeps.Has(field.Name) {
			want = projected
		}
		if !reflect.DeepEqual(fieldOf(got, field.Name), fieldOf(want, field.Name)) {
			t.Errorf("%s was not rehydrated by its rule", field.Name)
		}
	}
}

func TestRehydrateKeepsWhatTheProjectionSets(t *testing.T) {
	canonical := filledMessage("canonical")
	projected := filledMessage("projected")
	projected.ID = canonical.ID
	got := api.RehydrateTranscriptProjectionFields(projected, canonical)
	for _, field := range messageFields() {
		want := projected
		if api.RehydrateCanonical.Has(field.Name) {
			want = canonical
		}
		if field.Name == "ModelReasoning" {
			continue // restored only for an unchanged assistant turn
		}
		if !reflect.DeepEqual(fieldOf(got, field.Name), fieldOf(want, field.Name)) {
			t.Errorf("%s was not kept by its rule", field.Name)
		}
	}
}
