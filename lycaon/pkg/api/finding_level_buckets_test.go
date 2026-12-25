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
	rankCases := []struct {
		level FindingLevel
		want  int
	}{
		{FindingLevelCritical, 0},
		{FindingLevelHigh, 1},
		{FindingLevelMedium, 2},
		{FindingLevelLow, 3},
		{FindingLevelInfo, 4},
		{FindingLevelUnknown, 5},
		{"", 5},
		{FindingLevel("malformed"), 5},
	}
	for _, tc := range rankCases {
		if got := FindingLevelRank(tc.level); got != tc.want {
			t.Fatalf("FindingLevelRank(%q) = %d, want %d", tc.level, got, tc.want)
		}
	}

	floorCases := []struct {
		level FindingLevel
		floor FindingLevel
		want  bool
	}{
		{FindingLevelCritical, FindingLevelHigh, true},
		{FindingLevelHigh, FindingLevelHigh, true},
		{FindingLevelMedium, FindingLevelHigh, false},
		{FindingLevelLow, FindingLevelHigh, false},
		{FindingLevelInfo, FindingLevelInfo, true},
		{FindingLevelUnknown, FindingLevelInfo, false},
		{"", FindingLevelInfo, false},
		{FindingLevel("malformed"), FindingLevelInfo, false},
		{FindingLevelCritical, "", false},
		{FindingLevelCritical, FindingLevelUnknown, false},
		{FindingLevelLow, FindingLevel("malformed"), false},
		{FindingLevelCritical, FindingLevel("malformed"), false},
	}
	for _, tc := range floorCases {
		if got := FindingLevelAtOrAbove(tc.level, tc.floor); got != tc.want {
			t.Fatalf("FindingLevelAtOrAbove(%q, %q) = %v, want %v", tc.level, tc.floor, got, tc.want)
		}
	}
}
