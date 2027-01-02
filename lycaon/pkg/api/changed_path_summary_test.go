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

func TestChangedPathSummaryCloneIsolatesSlices(t *testing.T) {
	t.Parallel()

	// 1. Nil slices stay nil.
	nilSummary := api.ChangedPathSummary{Files: 1}
	nilClone := nilSummary.Clone()
	if nilClone.Groups != nil || nilClone.Sample != nil {
		t.Fatalf("nil slices became non-nil: groups=%#v sample=%#v", nilClone.Groups, nilClone.Sample)
	}

	// 2. Empty non-nil slices with spare capacity stay non-nil and do not alias
	// when appended independently in either direction.
	emptyOrig := api.ChangedPathSummary{
		Groups: make([]api.ChangedPathGroup, 0, 4),
		Sample: make([]string, 0, 4),
	}
	emptyClone := emptyOrig.Clone()
	if emptyClone.Groups == nil || len(emptyClone.Groups) != 0 || emptyClone.Sample == nil || len(emptyClone.Sample) != 0 {
		t.Fatalf("empty non-nil slices not preserved: groups=%#v sample=%#v", emptyClone.Groups, emptyClone.Sample)
	}
	emptyOrig.Groups = append(emptyOrig.Groups, api.ChangedPathGroup{Segment: "orig-dir", Files: 1})
	emptyClone.Groups = append(emptyClone.Groups, api.ChangedPathGroup{Segment: "clone-dir", Files: 2})
	emptyOrig.Sample = append(emptyOrig.Sample, "orig.go")
	emptyClone.Sample = append(emptyClone.Sample, "clone.go")
	if emptyOrig.Groups[0].Segment != "orig-dir" || emptyClone.Groups[0].Segment != "clone-dir" {
		t.Fatalf("empty-slice Groups aliased on append: orig=%+v clone=%+v", emptyOrig.Groups, emptyClone.Groups)
	}
	if emptyOrig.Sample[0] != "orig.go" || emptyClone.Sample[0] != "clone.go" {
		t.Fatalf("empty-slice Sample aliased on append: orig=%+v clone=%+v", emptyOrig.Sample, emptyClone.Sample)
	}

	// Reverse append order (clone first, then orig) also stays isolated.
	emptyOrig2 := api.ChangedPathSummary{
		Groups: make([]api.ChangedPathGroup, 0, 4),
		Sample: make([]string, 0, 4),
	}
	emptyClone2 := emptyOrig2.Clone()
	emptyClone2.Groups = append(emptyClone2.Groups, api.ChangedPathGroup{Segment: "clone-first", Files: 1})
	emptyOrig2.Groups = append(emptyOrig2.Groups, api.ChangedPathGroup{Segment: "orig-second", Files: 2})
	emptyClone2.Sample = append(emptyClone2.Sample, "clone-first.go")
	emptyOrig2.Sample = append(emptyOrig2.Sample, "orig-second.go")
	if emptyClone2.Groups[0].Segment != "clone-first" || emptyOrig2.Groups[0].Segment != "orig-second" {
		t.Fatalf("reverse-append Groups aliased: orig=%+v clone=%+v", emptyOrig2.Groups, emptyClone2.Groups)
	}
	if emptyClone2.Sample[0] != "clone-first.go" || emptyOrig2.Sample[0] != "orig-second.go" {
		t.Fatalf("reverse-append Sample aliased: orig=%+v clone=%+v", emptyOrig2.Sample, emptyClone2.Sample)
	}

	// 3. Non-empty slices with spare capacity isolate mutations and appends in both directions.
	groupsWithCap := make([]api.ChangedPathGroup, 1, 4)
	groupsWithCap[0] = api.ChangedPathGroup{Segment: "src", Files: 2, InScope: 1}
	sampleWithCap := make([]string, 1, 4)
	sampleWithCap[0] = "src/a.go"
	orig := api.ChangedPathSummary{Files: 2, Groups: groupsWithCap, Sample: sampleWithCap}
	cp := orig.Clone()
	cp.Sample[0] = "mutated"
	cp.Groups[0].Segment = "mutated"
	orig.Sample = append(orig.Sample, "src/orig.go")
	cp.Sample = append(cp.Sample, "src/clone.go")
	orig.Groups = append(orig.Groups, api.ChangedPathGroup{Segment: "orig-extra"})
	cp.Groups = append(cp.Groups, api.ChangedPathGroup{Segment: "clone-extra"})
	if orig.Sample[0] != "src/a.go" || orig.Sample[1] != "src/orig.go" || cp.Sample[1] != "src/clone.go" {
		t.Fatalf("non-empty Sample aliased: orig=%+v clone=%+v", orig.Sample, cp.Sample)
	}
	if orig.Groups[0].Segment != "src" || orig.Groups[1].Segment != "orig-extra" || cp.Groups[1].Segment != "clone-extra" {
		t.Fatalf("non-empty Groups aliased: orig=%+v clone=%+v", orig.Groups, cp.Groups)
	}
}
