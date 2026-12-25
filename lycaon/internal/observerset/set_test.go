package observerset

import (
	"slices"
	"testing"
)

func TestDeliveryUnderWayFollowsTheSet(t *testing.T) {
	var set Set[func()]
	var called []string
	var withdrawThird func()
	set.Add(func() {
		called = append(called, "first")
		withdrawThird()
		set.Add(func() { called = append(called, "late") })
	})
	set.Add(func() { called = append(called, "second") })
	withdrawThird = set.Add(func() { called = append(called, "third") })
	set.Add(func() { called = append(called, "fourth") })

	for observe := range set.All() {
		observe()
	}

	if want := []string{"first", "second", "fourth"}; !slices.Equal(called, want) {
		t.Fatalf("called %v, want %v", called, want)
	}
}

func TestAnObserverWithdrawsItselfDuringItsCall(t *testing.T) {
	var set Set[func()]
	calls := 0
	var withdraw func()
	withdraw = set.Add(func() {
		calls++
		withdraw()
		withdraw()
	})
	for range 2 {
		for observe := range set.All() {
			observe()
		}
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
}
