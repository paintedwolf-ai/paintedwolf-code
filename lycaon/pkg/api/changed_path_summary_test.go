package api_test

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestChangedPathSummaryEmptyCoversEveryField(t *testing.T) {
	t.Parallel()

	if !(api.ChangedPathSummary{Groups: []api.ChangedPathGroup{}, Sample: []string{}}).Empty() {
		t.Fatal("a summary without counts, groups, samples or paths must be empty")
	}
	typ := reflect.TypeFor[api.ChangedPathSummary]()
	for i := range typ.NumField() {
		var summary api.ChangedPathSummary
		field := reflect.ValueOf(&summary).Elem().Field(i)
		switch field.Kind() {
		case reflect.Int:
			field.SetInt(1)
		case reflect.String:
			field.SetString("paths")
		case reflect.Slice:
			field.Set(reflect.MakeSlice(field.Type(), 1, 1))
		default:
			t.Fatalf("ChangedPathSummary.%s has kind %s; teach this test to populate it", typ.Field(i).Name, field.Kind())
		}
		if summary.Empty() {
			t.Errorf("Empty() ignores ChangedPathSummary.%s", typ.Field(i).Name)
		}
	}
}

func TestChangedPathSummaryCloneOwnsItsSlices(t *testing.T) {
	t.Parallel()

	orig := api.ChangedPathSummary{
		Files:  2,
		Groups: []api.ChangedPathGroup{{Segment: "src", Files: 2, InScope: 1}},
		Sample: []string{"src/a.go", "src/b.go"},
	}
	cp := orig.Clone()
	cp.Sample[0] = "mutated"
	cp.Groups[0].Segment = "mutated"
	if orig.Sample[0] != "src/a.go" || orig.Groups[0].Segment != "src" {
		t.Fatal("Clone shared slice backing array")
	}
}
