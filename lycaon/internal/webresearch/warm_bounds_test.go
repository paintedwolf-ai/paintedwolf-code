package webresearch

import (
	"reflect"
	"testing"
)

func TestUnionHostsBoundsAndDeduplication(t *testing.T) {
	t.Parallel()

	// Negative: empty/nil slices produce empty slice; heavily duplicated host lists deduplicate without inflating output.
	if got := unionHosts(nil, nil); len(got) != 0 {
		t.Fatalf("unionHosts(nil, nil) = %v, want empty", got)
	}
	dups := make([]string, 256)
	for i := range dups {
		dups[i] = "docs.example.com"
	}
	deduped := unionHosts(dups, dups)
	if !reflect.DeepEqual(deduped, []string{"docs.example.com"}) {
		t.Fatalf("unionHosts(dups) = %v, want [docs.example.com]", deduped)
	}

	// Positive control: distinct and overlapping hosts merge in first-seen order.
	got := unionHosts([]string{"a.example.com", "b.example.com"}, []string{"b.example.com", "c.example.com"})
	want := []string{"a.example.com", "b.example.com", "c.example.com"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unionHosts(valid) = %v, want %v", got, want)
	}
}
