package advisory

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestAdvisoryCollectBoundsAndDeduplication(t *testing.T) {
	t.Parallel()

	// Negative: nil ref and empty/whitespace-only aliases yield nil without panic.
	if got := AllIDs(nil); got != nil {
		t.Fatalf("AllIDs(nil) = %v, want nil", got)
	}
	if got := BuildAdvisoryRef("", "   ", "\t"); got != nil {
		t.Fatalf("BuildAdvisoryRef(empty) = %+v, want nil", got)
	}

	// Negative: heavily duplicated aliases collapse to a bounded unique set.
	dups := make([]string, 500)
	for i := range dups {
		dups[i] = "CVE-2025-12345"
	}
	ref := &api.AdvisoryRef{
		OSVID:   "GHSA-1111-2222-3333",
		CVEIDs:  []string{"CVE-2025-12345", "CVE-2025-12345"},
		GHSAIDs: []string{"GHSA-1111-2222-3333"},
		Aliases: dups,
	}
	got := AllIDs(ref)
	want := []string{"CVE-2025-12345", "GHSA-1111-2222-3333"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("AllIDs(dedup) = %v, want %v", got, want)
	}

	// Positive control: distinct IDs across all slices are collected, normalized, and sorted.
	built := BuildAdvisoryRef("GO-2025-0001", "CVE-2025-9999", "GHSA-aaaa-bbbb-cccc")
	if built == nil {
		t.Fatal("BuildAdvisoryRef returned nil for valid advisory")
	}
	all := AllIDs(built)
	wantAll := []string{"CVE-2025-9999", "GHSA-aaaa-bbbb-cccc", "GO-2025-0001"}
	if !reflect.DeepEqual(all, wantAll) {
		t.Fatalf("AllIDs(valid) = %v, want %v", all, wantAll)
	}
}
