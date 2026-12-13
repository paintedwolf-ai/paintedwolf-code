package api

import "testing"

func TestFindingLevelBucketsContainUnknownExactlyOnce(t *testing.T) {
	seen := map[string]bool{}
	for _, level := range DefaultFindingLevelBucketKeys() {
		if seen[level] {
			t.Fatalf("duplicate histogram bucket %q", level)
		}
		seen[level] = true
	}
	if !seen[string(FindingLevelUnknown)] || len(seen) != len(AllFindingLevelValues()) {
		t.Fatalf("buckets differ from the wire vocabulary: %v", seen)
	}
}

func TestFindingLevelRankAndFloorFailClosed(t *testing.T) {
	if got := FindingLevelRank(FindingLevelInfo); got != 4 {
		t.Fatalf("FindingLevelRank(info) = %d, want 4", got)
	}
	if got := FindingLevelRank(FindingLevelUnknown); got != 5 {
		t.Fatalf("FindingLevelRank(unknown) = %d, want 5", got)
	}
	if FindingLevelAtOrAbove(FindingLevelCritical, "") {
		t.Fatal("FindingLevelAtOrAbove with empty floor must fail closed")
	}
	if !FindingLevelAtOrAbove(FindingLevelHigh, FindingLevelHigh) {
		t.Fatal("high must meet high floor")
	}
	if FindingLevelAtOrAbove(FindingLevelLow, FindingLevelHigh) {
		t.Fatal("low must not meet high floor")
	}
}
