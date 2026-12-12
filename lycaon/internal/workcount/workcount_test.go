package workcount

import (
	"testing"
	"time"
)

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

// A high-water count rises only to a larger value, and only a rise advances
// the sequence.
func TestRaiseKeepsTheHighWaterMark(t *testing.T) {
	f := For("workcount_raise_test")
	before := Sequence()
	f.Raise("peak", 3)
	f.Raise("peak", 2)
	f.Raise("peak", 3)
	if got := f.Count("peak"); got != 3 {
		t.Fatalf("peak = %d, want 3", got)
	}
	if got := Sequence() - before; got != 1 {
		t.Fatalf("one rise advanced the sequence by %d", got)
	}
	f.Raise("peak", 5)
	if got := f.Count("peak"); got != 5 {
		t.Fatalf("peak = %d, want 5", got)
	}
}

// Periodic wakes are counted by loop but leave the sequence and change signal
// alone; the gauges keep the shortest period and the peak instance count.
func TestPeriodicWakesCountWithoutAdvancingSequence(t *testing.T) {
	select {
	case <-Changed():
	default:
	}
	before, wakes := Sequence(), periodicWakes.Count("workcount_periodic_test")
	first := StartPeriodic("workcount_periodic_test", 2*time.Second)
	second := StartPeriodic("workcount_periodic_test", time.Second)
	first.Wake()
	second.Wake()
	second.Wake()
	second.Stop()
	first.Stop()
	if got := periodicWakes.Count("workcount_periodic_test") - wakes; got != 3 {
		t.Fatalf("three wakes counted %d", got)
	}
	if Sequence() != before {
		t.Fatal("periodic wakes advanced the sequence")
	}
	select {
	case <-Changed():
		t.Fatal("periodic wakes signalled a change")
	default:
	}
	periods, peaks, _ := PeriodicGauges()
	if periods["workcount_periodic_test"] != 1000 || peaks["workcount_periodic_test"] != 2 {
		t.Fatalf("period %d ms and peak %d instances, want 1000 and 2", periods["workcount_periodic_test"], peaks["workcount_periodic_test"])
	}
}

// A loop declares its statements per wake, and only statements run under its
// context count toward it, without advancing the sequence.
func TestLoopStatementsCountUnderItsContext(t *testing.T) {
	loop := StartPeriodic("workcount_loop_statements_test", time.Second)
	defer loop.Stop()
	loop.DeclareStatements(3)
	loop.DeclareStatements(2)
	before, counted := Sequence(), loopStatements.Count("workcount_loop_statements_test")
	CountStatement(loop.Context(t.Context()))
	CountStatement(t.Context())
	if got := loopStatements.Count("workcount_loop_statements_test") - counted; got != 1 {
		t.Fatalf("one labelled statement counted %d", got)
	}
	if Sequence() != before {
		t.Fatal("loop statement attribution advanced the sequence")
	}
	if _, _, declared := PeriodicGauges(); declared["workcount_loop_statements_test"] != 3 {
		t.Fatalf("declared statements per wake %d, want 3", declared["workcount_loop_statements_test"])
	}
}

// A wake armed for the full period is periodic; one armed sooner is counted
// work that advances the sequence.
func TestWakeAfterSeparatesScheduledWakes(t *testing.T) {
	loop := StartPeriodic("workcount_wake_after_test", time.Minute)
	defer loop.Stop()
	before, periodic, scheduled := Sequence(), periodicWakes.Count("workcount_wake_after_test"), scheduledWakes.Count("workcount_wake_after_test")
	loop.WakeAfter(time.Minute, time.Minute)
	loop.WakeAfter(time.Second, time.Minute)
	if periodicWakes.Count("workcount_wake_after_test")-periodic != 1 || scheduledWakes.Count("workcount_wake_after_test")-scheduled != 1 {
		t.Fatal("wakes were not split into one periodic and one scheduled")
	}
	if got := Sequence() - before; got != 1 {
		t.Fatalf("one scheduled wake advanced the sequence by %d", got)
	}
}
