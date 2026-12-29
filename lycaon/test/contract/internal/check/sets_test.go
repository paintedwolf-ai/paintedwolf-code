package check

import "testing"

func TestSortedSetEqualRejectsDuplicateMaskingMissingElement(t *testing.T) {
	if SortedSetEqual([]string{"a", "b"}, []string{"a", "a"}) {
		t.Fatal("SortedSetEqual([a b], [a a]) = true, want false")
	}
	if SortedSetEqual([]string{"a", "a"}, []string{"a", "b"}) {
		t.Fatal("SortedSetEqual([a a], [a b]) = true, want false")
	}
	if !SortedSetEqual([]string{"b", "a"}, []string{"a", "b"}) {
		t.Fatal("SortedSetEqual([b a], [a b]) = false, want true")
	}
}
