package workcount

import "testing"

func TestFamiliesCountByKeyAndSnapshot(t *testing.T) {
	f := For("workcount_test")
	if For("workcount_test") != f {
		t.Fatal("For returned a second family for one name")
	}
	f.Inc("a")
	f.Add("a", 2)
	f.Inc("b")
	if got := f.Count("a"); got != 3 {
		t.Fatalf("a = %d, want 3", got)
	}
	if got := f.Count("unused"); got != 0 {
		t.Fatalf("unused = %d, want 0", got)
	}
	snap := Snapshot()["workcount_test"]
	if snap["a"] != 3 || snap["b"] != 1 || len(snap) != 2 {
		t.Fatalf("snapshot %v", snap)
	}
	For("workcount_test_empty")
	if _, ok := Snapshot()["workcount_test_empty"]; ok {
		t.Fatal("an empty family appeared in the snapshot")
	}
}

// Increments raise the sequence once each and leave one pending change signal.
func TestIncrementsRaiseSequenceAndSignalChange(t *testing.T) {
	select {
	case <-Changed():
	default:
	}
	before := Sequence()
	f := For("workcount_sequence_test")
	f.Inc("a")
	f.Add("b", 5)
	if got := Sequence() - before; got != 2 {
		t.Fatalf("two increments raised the sequence by %d", got)
	}
	select {
	case <-Changed():
	default:
		t.Fatal("increments left no change signal")
	}
	select {
	case <-Changed():
		t.Fatal("two increments left more than one change signal")
	default:
	}
}
