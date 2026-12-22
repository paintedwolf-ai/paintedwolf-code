package queryengine

import (
	"math"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
)

// ComputeDueTime calculates the earliest future wall-clock instant at which
// any recorded clock comparison changes truth for any row produced in this
// evaluation (SD21 §8). It evaluates all recorded comparisons, including those
// nested inside OR branches, never relying on SQLite xBestIndex.
func ComputeDueTime(
	comparisons []sqlshape.ClockComparison,
	clockRows []Row,
	nextGenerated *time.Time,
	nowWall time.Time,
	nowMono time.Duration,
	subAnchor time.Time,
) (time.Time, bool) {
	var earliest time.Time
	consider := func(t time.Time) {
		if t.IsZero() || !t.After(nowWall) {
			return
		}
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}

	if nextGenerated != nil {
		consider(nextGenerated.UTC())
	}

	for _, cmp := range comparisons {
		thresholdMS, ok := paramAsDurationMS(cmp.Value)
		if !ok {
			continue
		}
		// For > thresholdMS, truth flips 1ms after thresholdMS (or next millisecond);
		// for >= thresholdMS, truth flips at thresholdMS.
		targetMS := thresholdMS
		if cmp.Op == ">" || cmp.Op == "<=" {
			targetMS = thresholdMS + 1
		}
		if targetMS < 0 {
			continue
		}
		targetDur := time.Duration(targetMS) * time.Millisecond

		// Subscription-scoped elapsed relation (no stored instant on rows).
		if cmp.StoredInstantColumn == "" && cmp.Clock == sqlshape.ClockWall {
			if !subAnchor.IsZero() {
				consider(subAnchor.Add(targetDur).UTC())
			}
			continue
		}

		// Row-backed clock columns (e.g. process_details.quiet_ms on monotonic clock).
		for _, r := range clockRows {
			switch cmp.Clock {
			case sqlshape.ClockWall:
				if r.StoredWall != nil && !r.StoredWall.IsZero() {
					consider(r.StoredWall.Add(targetDur).UTC())
				}
			case sqlshape.ClockMonotonic:
				if r.StoredMono != nil {
					elapsed := nowMono - *r.StoredMono
					if elapsed < targetDur {
						remaining := targetDur - elapsed
						consider(nowWall.Add(remaining).UTC())
					}
				}
			}
		}
	}

	if earliest.IsZero() {
		return time.Time{}, false
	}
	return earliest.UTC(), true
}

func paramAsDurationMS(v sqlshape.ParamValue) (int64, bool) {
	switch v.Type {
	case sqlshape.ParamInteger:
		return v.Int64, true
	case sqlshape.ParamReal:
		if math.IsNaN(v.Float64) || math.IsInf(v.Float64, 0) {
			return 0, false
		}
		return int64(math.Ceil(v.Float64)), true
	default:
		return 0, false
	}
}
