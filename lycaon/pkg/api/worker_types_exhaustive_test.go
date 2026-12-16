package api_test

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestChangedPathSummaryEmptyAndClone(t *testing.T) {
	t.Parallel()

	if !(api.ChangedPathSummary{}).Empty() {
		t.Fatal("zero ChangedPathSummary must be empty")
	}
	orig := api.ChangedPathSummary{
		Files:  2,
		Groups: []api.ChangedPathGroup{{Segment: "src", Files: 2, InScope: 1}},
		Sample: []string{"src/a.go", "src/b.go"},
	}
	if orig.Empty() {
		t.Fatal("non-zero ChangedPathSummary must not be empty")
	}
	cp := orig.Clone()
	cp.Sample[0] = "mutated"
	cp.Groups[0].Segment = "mutated"
	if orig.Sample[0] != "src/a.go" || orig.Groups[0].Segment != "src" {
		t.Fatal("Clone shared slice backing array")
	}
}
