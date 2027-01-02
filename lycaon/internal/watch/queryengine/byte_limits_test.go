package queryengine

import (
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testutil"
)

func upTo(n int) []int {
	ids := make([]int, n)
	for i := range ids {
		ids[i] = i + 1
	}
	return ids
}

// unread returns the bytes of the rows that no message has shown.
func (j *journey) unread() int64 {
	j.t.Helper()
	unread, _, err := j.engine.store.Unread(j.t.Context(), "s", journeyWatch)
	testutil.FailErr(j.t, "count the unread rows", err)
	return unread
}

// However large the rows are and however many of them gather while nobody reads,
// each is told once, in fires of a bounded size.
func TestEveryRowIsToldOnceWithinTheByteLimits(t *testing.T) {
	for _, tc := range []struct{ rows, wide int }{
		{3, MaxFireBytes / 3},
		{4, 2 * MaxFireBytes},
		{3, MaxUnreadBytes + 1},
		{90, 3 * MaxFireBytes / 10},
		{2*OccurrencePageSize + 1, 1},
		{2*OccurrencePageSize + 1, MaxUnreadBytes / OccurrencePageSize},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d rows of %d/restart=%t", tc.rows, tc.wide, restart), func(t *testing.T) {
				j := newJourney(t, sqlshape.ModeOccurrence)
				j.wide = tc.wide
				j.register()
				j.kept = true
				for range tc.rows {
					j.write()
				}
				j.settle()
				largest := int64(max(MaxFireBytes, tc.wide+100))
				if unread := j.unread(); unread >= MaxUnreadBytes+largest {
					t.Fatalf("%d bytes are unread", unread)
				}
				if restart {
					j.boot()
				}
				j.kept = false
				j.settle()

				if !slices.Equal(j.told, upTo(tc.rows)) {
					t.Fatalf("told %d rows of %d: %v", len(j.told), tc.rows, j.told)
				}
				stops := 0
				for _, fire := range j.fires {
					if _, size := fittingRows(fire.Rows); size > largest || len(fire.Rows) == 0 || fire.OmittedCount != 0 {
						t.Errorf("a fire has %d rows of %d bytes and leaves out %d", len(fire.Rows), size, fire.OmittedCount)
					}
					if fire.CollectingStopped {
						stops++
					}
				}
				if stopped := tc.rows*tc.wide >= MaxUnreadBytes; stopped != (stops > 0) {
					t.Errorf("%d fires say that collecting stopped", stops)
				}
			})
		}
	}
}

// What the source kept from before the registration is told to its end, also when
// nothing is written afterwards.
func TestARetainedBacklogIsToldWithoutAnotherWrite(t *testing.T) {
	for _, rows := range []int{0, 1, OccurrencePageSize, OccurrencePageSize + 1, 3 * OccurrencePageSize} {
		t.Run(fmt.Sprint(rows), func(t *testing.T) {
			j := newJourney(t, sqlshape.ModeOccurrence)
			j.since = sqlshape.SinceRetained
			for range rows {
				j.write()
			}
			j.register()
			j.settle()
			if !slices.Equal(j.told, upTo(rows)) {
				t.Fatalf("told %d rows of %d", len(j.told), rows)
			}
		})
	}
}

// A fire that is read while the engine counts what is unread gives the held
// watch its turn.
func TestAFireReadDuringTheCountIsNotMissed(t *testing.T) {
	j := newJourney(t, sqlshape.ModeOccurrence)
	j.wide = MaxUnreadBytes
	j.register()
	j.kept = true
	j.write()
	j.settle()
	j.onStep = func(name string) {
		if name == "counted the unread rows" {
			j.onStep = nil
			j.take()
		}
	}
	j.write()
	j.settle()
	j.take()
	if !slices.Equal(j.told, []int{1, 2}) {
		t.Fatalf("told %v, want rows 1 and 2", j.told)
	}
}

// After collecting stopped, a condition is told if it holds then, whether it had
// held all along or only again. One that nobody had to hold back is not.
func TestAConditionAfterAStopIsToldAsItIsThen(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*journey)
		fires  int
	}{
		{"nothing changed", func(*journey) {}, 1},
		{"held again", func(j *journey) { j.empty(); j.write() }, 2},
		{"holds no more", func(j *journey) { j.write(); j.empty() }, 1},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/restart=%t", tc.name, restart), func(t *testing.T) {
				j := newJourney(t, sqlshape.ModeSatisfied)
				j.wide, j.repeats, j.kept = MaxUnreadBytes, true, true
				j.register()
				j.write()
				j.settle()
				tc.change(j)
				j.settle()
				if restart {
					j.boot()
					j.settle()
				}
				j.kept = false
				j.settle()
				if len(j.fires) != tc.fires {
					t.Fatalf("%d fires, want %d", len(j.fires), tc.fires)
				}
			})
		}
	}
}

// A change is one fire. It has the rows that fit and says how many do not.
func TestAChangeSaysHowManyRowsItLeavesOut(t *testing.T) {
	j := newJourney(t, sqlshape.ModeChange)
	j.wide = 3 * MaxFireBytes / 10
	j.register()
	for range 10 {
		j.write()
	}
	j.settle()
	if len(j.fires) != 1 {
		t.Fatalf("%d fires", len(j.fires))
	}
	if fire := j.fires[0]; len(fire.Rows) != 3 || fire.OmittedCount != 7 || fire.TotalCount != 10 {
		t.Fatalf("a fire has %d rows, leaves out %d and counts %d", len(fire.Rows), fire.OmittedCount, fire.TotalCount)
	}
}
