package personwait

import (
	"context"
	"testing"
	"time"
)

// A wait anywhere in a group pauses the limits of all its work, also those that
// start during the wait, and no limit outside the group.
func TestAGroupPausesItsLimitsTogether(t *testing.T) {
	clock := &budgetClock{now: time.Unix(0, 0), timers: map[int]budgetTimer{}}
	spent := map[string]bool{}
	limit := func(ctx context.Context, name string) *Budget {
		_, budget := Limit(ctx, clock, 5*time.Second, func() { spent[name] = true })
		t.Cleanup(budget.Close)
		return budget
	}
	outside := context.Background()
	outer := WithGroup(outside)
	inner := WithGroup(outer)
	limit(outside, "outside")
	before := limit(inner, "before")
	clock.advance(2 * time.Second)

	endFirst, endSecond := Begin(outer), Begin(inner)
	limit(inner, "during")
	clock.advance(time.Hour)
	endFirst()
	clock.advance(time.Hour)
	if !spent["outside"] || spent["before"] || spent["during"] {
		t.Fatalf("spent during the wait: %v", spent)
	}
	if left := before.Remaining(); left != 3*time.Second || !before.End().Equal(clock.now.Add(left)) {
		t.Fatalf("remaining %v, end %v at %v", left, before.End(), clock.now)
	}
	endSecond()
	clock.advance(3 * time.Second)
	if !spent["before"] || spent["during"] {
		t.Fatalf("spent after the remaining time: %v", spent)
	}
	clock.advance(2 * time.Second)
	if !spent["during"] {
		t.Fatal("the later limit never ended")
	}
}
