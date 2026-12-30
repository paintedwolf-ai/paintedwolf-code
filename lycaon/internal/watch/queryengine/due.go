package queryengine

import (
	"math"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
)

// ComputeDueTime returns the earliest instant after the snapshot at which time
// alone can change the statement's result: a value that was read reaches one it
// is compared with, or a generated relation has its next row. The comparisons
// include those inside OR.
func ComputeDueTime(comparisons []sqlshape.ClockComparison, snap EvalSnapshot) (time.Time, bool) {
	due := snap.NextGenerated
	if due.IsZero() {
		due = snap.GeneratedUntil
	}
	for _, cmp := range comparisons {
		target, ok := changesAt(cmp)
		if !ok {
			continue
		}
		for _, value := range snap.ClockValues {
			if value.Relation != cmp.Relation || value.Column != cmp.Column || value.Ms >= target {
				continue
			}
			at := snap.WallClock.Add(time.Duration(target-value.Ms) * time.Millisecond)
			if due.IsZero() || at.Before(due) {
				due = at
			}
		}
	}
	return due.UTC(), !due.IsZero()
}

// neverDue refuses a statement over a generated relation that has no row now
// and none as far ahead as the search goes.
func neverDue(snap EvalSnapshot) *sqlshape.Refusal {
	if snap.GeneratedUntil.IsZero() || !snap.NextGenerated.IsZero() || len(snap.Rows) > 0 {
		return nil
	}
	return &sqlshape.Refusal{Reason: sqlshape.RefusalNeverDue, HorizonDays: int(math.Ceil(snap.GeneratedUntil.Sub(snap.WallClock).Hours() / 24))}
}

// changesAt returns the first whole millisecond value at which a comparison
// with a growing value gives its other answer.
func changesAt(cmp sqlshape.ClockComparison) (int64, bool) {
	var limit float64
	switch cmp.Value.Type {
	case sqlshape.ParamInteger:
		limit = float64(cmp.Value.Int64)
	case sqlshape.ParamReal:
		limit = cmp.Value.Float64
	default:
		return 0, false
	}
	if cmp.Op == ">" || cmp.Op == "<=" {
		limit = math.Floor(limit) + 1
	}
	limit = math.Ceil(limit)
	// A longer time does not fit a duration, and no watch lives that long.
	if math.IsNaN(limit) || math.Abs(limit) > float64(math.MaxInt64/int64(time.Millisecond)) {
		return 0, false
	}
	return int64(limit), true
}
