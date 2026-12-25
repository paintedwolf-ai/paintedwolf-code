package watch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
)

const timerAnchorCursorKey = "timer:anchor"

// NextTimerOccurrences returns up to count strictly-after UTC firing instants for a timer condition.
func NextTimerOccurrences(cond awaitstore.Condition, anchor, after time.Time, count int) ([]time.Time, error) {
	if cond.Kind != "timer" || count <= 0 {
		return nil, nil
	}
	anchor = anchor.UTC()
	after = after.UTC()
	if cond.DelayMS > 0 {
		return nextIntervalOccurrences(anchor, after, time.Duration(cond.DelayMS)*time.Millisecond, count), nil
	}
	if cond.EveryMinutes > 0 {
		return nextIntervalOccurrences(anchor, after, time.Duration(cond.EveryMinutes)*time.Minute, count), nil
	}
	loc, err := loadConditionLocation(cond.TimeZone)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cond.At) != "" {
		atTime, err := resolveTimerAtInstant(cond.At, loc)
		if err != nil {
			return nil, err
		}
		if atTime.After(after) {
			return []time.Time{atTime}, nil
		}
		return nil, nil
	}
	if cond.Calendar != nil {
		return nextCalendarOccurrences(*cond.Calendar, loc, after, count)
	}
	return nil, nil
}

func nextIntervalOccurrences(anchor, after time.Time, step time.Duration, count int) []time.Time {
	if step <= 0 || count <= 0 {
		return nil
	}
	var firstK int64 = 1
	if !after.Before(anchor) {
		elapsed := after.Sub(anchor)
		firstK = int64(elapsed/step) + 1
	}
	out := make([]time.Time, 0, count)
	for k := firstK; len(out) < count; k++ {
		cand := anchor.Add(time.Duration(k) * step).UTC()
		if cand.After(after) {
			out = append(out, cand)
		}
	}
	return out
}

func loadConditionLocation(tz string) (*time.Location, error) {
	tz = strings.TrimSpace(tz)
	if tz == "" || strings.EqualFold(tz, "Local") {
		return time.UTC, nil
	}
	return time.LoadLocation(tz)
}

func resolveTimerAtInstant(raw string, loc *time.Location) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return parsed.UTC(), nil
	}
	return resolveCivilMinute(raw, loc)
}

func resolveCivilMinute(raw string, loc *time.Location) (time.Time, error) {
	const layout = "2006-01-02T15:04"
	civil, err := time.Parse(layout, raw)
	if err != nil || civil.Format(layout) != raw {
		return time.Time{}, fmt.Errorf("invalid local minute")
	}
	return ResolveLocalWallMinute(loc, civil.Year(), civil.Month(), civil.Day(), civil.Hour(), civil.Minute()), nil
}

// ResolveLocalWallMinute maps a calendar date and HH:MM in loc to UTC:
// repeated fall-back minutes fire once at their first instance; skipped
// spring-forward minutes fire at the first valid minute after the gap.
func ResolveLocalWallMinute(loc *time.Location, year int, month time.Month, day, hour, minute int) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	// Search offset intervals in UTC order. A fold selects its first
	// interval, and a gap selects the start of the next interval.
	civil := time.Date(year, month, day, hour, minute, 0, 0, time.UTC)
	// Every IANA offset is within one day of UTC.
	limit := civil.Add(24 * time.Hour)
	for start := civil.Add(-24 * time.Hour); !start.After(limit); {
		local := start.In(loc)
		_, offset := local.Zone()
		_, end := local.ZoneBounds()
		candidate := civil.Add(-time.Duration(offset) * time.Second)
		if !candidate.After(start) {
			return start.UTC()
		}
		if end.IsZero() || candidate.Before(end) {
			return candidate
		}
		// Extrapolated zone bounds can end before the query instant on
		// December 31 of a leap year. Check each minute until they advance.
		if !end.After(start) {
			start = start.Add(time.Minute)
		} else {
			start = end
		}
	}
	return time.Time{}
}

func nextCalendarOccurrences(spec awaitstore.CalendarSpec, loc *time.Location, after time.Time, count int) ([]time.Time, error) {
	if len(spec.Days) == 0 || len(spec.Times) == 0 || count <= 0 {
		return nil, nil
	}
	type hm struct{ h, m int }
	parsedTimes := make([]hm, 0, len(spec.Times))
	for _, raw := range spec.Times {
		raw = strings.TrimSpace(raw)
		if len(raw) != 5 || raw[2] != ':' {
			return nil, fmt.Errorf("invalid calendar time %q", raw)
		}
		hh, errH := strconv.Atoi(raw[:2])
		mm, errM := strconv.Atoi(raw[3:])
		if errH != nil || errM != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
			return nil, fmt.Errorf("invalid calendar time %q", raw)
		}
		parsedTimes = append(parsedTimes, hm{h: hh, m: mm})
	}
	sort.Slice(parsedTimes, func(i, j int) bool {
		if parsedTimes[i].h != parsedTimes[j].h {
			return parsedTimes[i].h < parsedTimes[j].h
		}
		return parsedTimes[i].m < parsedTimes[j].m
	})

	startLocal := after.In(loc)
	startDate := time.Date(startLocal.Year(), startLocal.Month(), startLocal.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1)

	out := make([]time.Time, 0, count)
	seen := map[time.Time]bool{}
	maxDays := max(400, count*14)
	for d := 0; d < maxDays && len(out) < count; d++ {
		dayUTC := startDate.AddDate(0, 0, d)
		if !calendarMatchesWeekday(spec.Days, dayUTC.Weekday()) {
			continue
		}
		var dayCands []time.Time
		for _, tm := range parsedTimes {
			inst := ResolveLocalWallMinute(loc, dayUTC.Year(), dayUTC.Month(), dayUTC.Day(), tm.h, tm.m)
			if inst.After(after) && !seen[inst] {
				seen[inst] = true
				dayCands = append(dayCands, inst)
			}
		}
		sort.Slice(dayCands, func(i, j int) bool { return dayCands[i].Before(dayCands[j]) })
		for _, c := range dayCands {
			out = append(out, c)
			if len(out) == count {
				break
			}
		}
	}
	return out, nil
}

func calendarMatchesWeekday(days []string, wd time.Weekday) bool {
	name := strings.ToLower(wd.String())
	for _, entry := range days {
		switch strings.ToLower(strings.TrimSpace(entry)) {
		case calendarEveryDay:
			return true
		case calendarWeekdays:
			return wd >= time.Monday && wd <= time.Friday
		case name:
			return true
		}
	}
	return false
}

func timerCursorKey(altIdx int) string {
	return fmt.Sprintf("timer:last:%d", altIdx)
}

func watchTimerAnchor(reg Registration, fallback time.Time) time.Time {
	if raw := strings.TrimSpace(reg.Cursors[timerAnchorCursorKey]); raw != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return parsed.UTC()
		}
	}
	return fallback.UTC()
}

func scheduleWatchTimer(s *Store, reg Registration) {
	if s == nil || reg.Lifecycle.State != StateLive {
		return
	}
	_, earliest := earliestWatchTimer(reg, s.clock.Now())
	if earliest.IsZero() {
		s.heap.Remove(KindWatchTimer, reg.WatchID)
		return
	}
	s.heap.Upsert(KindWatchTimer, reg.WatchID, earliest)
}

func earliestWatchTimer(reg Registration, now time.Time) (int, time.Time) {
	anchor := watchTimerAnchor(reg, now)
	idx := -1
	var earliest time.Time
	for i, cond := range reg.Conditions {
		if cond.Kind != "timer" {
			continue
		}
		after := anchor
		if raw := strings.TrimSpace(reg.Cursors[timerCursorKey(i)]); raw != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil && parsed.After(after) {
				after = parsed.UTC()
			}
		}
		next, err := NextTimerOccurrences(cond, anchor, after, 1)
		if err != nil || len(next) == 0 {
			continue
		}
		// Expiry wins when a tick falls at or after ExpiresAt.
		if !next[0].Before(reg.Lifecycle.ExpiresAt) {
			continue
		}
		if earliest.IsZero() || next[0].Before(earliest) {
			idx, earliest = i, next[0]
		}
	}
	return idx, earliest
}

// dueTimer collects the ticks of one timer that are due and not yet reported.
// Only the earliest timer of a watch that ends with its first match counts.
func dueTimer(reg Registration, index int, now time.Time) (observation, error) {
	if !reg.Lifecycle.Repeat {
		if winner, _ := earliestWatchTimer(reg, now); winner != index {
			return observation{}, nil
		}
	}
	anchor := watchTimerAnchor(reg, now)
	after := anchor
	if raw := strings.TrimSpace(reg.Cursors[timerCursorKey(index)]); raw != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil && parsed.After(after) {
			after = parsed.UTC()
		}
	}
	due, err := collectDueTimerTicks(reg.Conditions[index], anchor, after, now, reg.Lifecycle.ExpiresAt, reg.Lifecycle.Repeat)
	if err != nil || len(due) == 0 {
		return observation{}, err
	}
	first, last := due[0].UTC().Format(time.RFC3339Nano), due[len(due)-1].UTC().Format(time.RFC3339Nano)
	missed := len(due) - 1
	evidence := map[string]any{"kind": "timer", "scheduled_at": last, "tick_count": len(due), "missed_ticks": missed}
	if missed > 0 {
		evidence["first_due_at"], evidence["last_due_at"] = first, last
	}
	return observation{
		match: &MatchInput{
			SourceKind:   "timer",
			OccurrenceID: fmt.Sprintf("timer:%d:%s", index, last),
			Outcome:      awaitstore.OutcomeSatisfied,
			Evidence:     evidence,
		},
		cursors: map[string]string{timerCursorKey(index): last},
	}, nil
}

func fireWatchTimer(ctx context.Context, s *Store, watchID string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	reg, err := loadRegistrationByIDTx(ctx, tx, watchID)
	_ = tx.Rollback()
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if reg.Lifecycle.State != StateLive {
		return nil
	}
	if !reg.Lifecycle.ExpiresAt.After(now) {
		return expireWatch(ctx, s, watchID, now)
	}

	for i, cond := range reg.Conditions {
		if cond.Kind != "timer" {
			continue
		}
		due := false
		var judged error
		_, _, err := observe(ctx, s, watchID, func(stored Registration) observation {
			seen, err := dueTimer(stored, i, now)
			due, judged = seen.match != nil, err
			return seen
		}, nil)
		if err := errors.Join(judged, err); err != nil {
			return err
		}
		if due && !reg.Lifecycle.Repeat {
			return nil
		}
	}

	rtx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	refreshed, err := loadRegistrationByIDTx(ctx, rtx, watchID)
	_ = rtx.Rollback()
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && refreshed.Lifecycle.State == StateLive {
		scheduleWatchTimer(s, refreshed)
	}
	return nil
}

func collectDueTimerTicks(cond awaitstore.Condition, anchor, after, now, expiresAt time.Time, repeat bool) ([]time.Time, error) {
	if !repeat {
		cands, err := NextTimerOccurrences(cond, anchor, after, 1)
		if err != nil || len(cands) == 0 {
			return nil, err
		}
		if !cands[0].After(now) && cands[0].Before(expiresAt) {
			return cands[:1], nil
		}
		return nil, nil
	}
	var due []time.Time
	cur := after
	const maxCatchupBatch = 512
	for len(due) < maxCatchupBatch {
		cands, err := NextTimerOccurrences(cond, anchor, cur, 32)
		if err != nil {
			return nil, err
		}
		if len(cands) == 0 {
			break
		}
		stopped := false
		for _, t := range cands {
			if t.After(now) || !t.Before(expiresAt) {
				stopped = true
				break
			}
			due = append(due, t)
			cur = t
			if len(due) >= maxCatchupBatch {
				stopped = true
				break
			}
		}
		if stopped {
			break
		}
	}
	return due, nil
}
