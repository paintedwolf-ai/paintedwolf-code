package relationtest

import "testing"

func TestUnresolvedReasonsReturnsIndependentCopy(t *testing.T) {
	first := UnresolvedReasons()
	if len(first) == 0 {
		t.Fatal("UnresolvedReasons returned no entries")
	}
	original := first[0]
	first[0] = Reason{Name: "mutated", Meaning: "mutated"}

	second := UnresolvedReasons()
	if second[0] != original {
		t.Fatalf("mutating returned slice affected package state: got %+v, want %+v", second[0], original)
	}
}
