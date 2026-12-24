package questionrelations

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/watch"
)

// Clock is the one reading of time that a watch evaluation gives its readers.
// Without one, a statement reads the time once for itself.
type Clock struct {
	Now time.Time
	// Since is when the reading subscription registered or last fired.
	Since time.Time
	// Zone applies where the statement names none.
	Zone string
	// After and Until bound the calendar minutes to generate by the instant
	// they are due: later than After, no later than Until. With a zero Until
	// the calendar holds the current minute.
	After, Until time.Time
}

type clockKey struct{}

// WithClock gives every reader below ctx one reading of time.
func WithClock(ctx context.Context, clock *Clock) context.Context {
	return context.WithValue(ctx, clockKey{}, clock)
}

// ClockFrom returns the evaluation's reading of time, or a fresh one.
func ClockFrom(ctx context.Context) Clock {
	if clock, ok := ctx.Value(clockKey{}).(*Clock); ok {
		return *clock
	}
	return Clock{Now: time.Now()}
}

// ReadElapsed returns the reading subscription's elapsed row, and 0 outside one.
func ReadElapsed(rc ReaderContext) []recordrelations.ElapsedRow {
	var ms int64
	if !rc.Clock.Since.IsZero() {
		ms = max(int64(0), rc.nowUTC().Sub(rc.Clock.Since).Milliseconds())
	}
	return []recordrelations.ElapsedRow{{Ms: ms}}
}

// Zone resolves an IANA zone name. An unnamed or local zone is UTC.
func Zone(name string) (string, *time.Location, error) {
	name = strings.TrimSpace(name)
	if name == "" || strings.EqualFold(name, "Local") {
		return "UTC", time.UTC, nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return "", nil, fmt.Errorf("unknown time zone %q", name)
	}
	name := loc.String()
	return name, loc, nil
}

// A calendar minute is numbered by its wall-clock time in its zone, so numbers
// of two zones do not compare. That is why the zone is the relation's epoch.

func minuteNumber(wall time.Time) int64 {
	return time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), 0, 0, time.UTC).Unix() / 60
}

// MinuteDue returns the instant at which a zone's numbered minute is due. It
// never decreases as the number grows.
func MinuteDue(loc *time.Location, number int64) time.Time {
	wall := time.Unix(number*60, 0).UTC()
	return watch.ResolveLocalWallMinute(loc, wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute())
}

// LastDueMinute returns the highest numbered minute that is due at now. In a
// repeated hour that is the hour's last minute, which was due in its first pass.
func LastDueMinute(loc *time.Location, now time.Time) int64 {
	const day = 24 * 60
	current := minuteNumber(now.In(loc))
	later := sort.Search(day, func(i int) bool { return MinuteDue(loc, current+int64(i)+1).After(now) })
	return current + int64(later)
}

// ReadCalendar returns the current minute, or every minute due in the bounds
// that the evaluation's clock gives.
func ReadCalendar(rc ReaderContext, req recordrelations.Request) ([]recordrelations.CalendarRow, error) {
	name := stringFilter(req, "zone")
	if name == "" {
		name = rc.Clock.Zone
	}
	name, loc, err := Zone(name)
	if err != nil {
		return nil, err
	}
	if rc.Clock.Until.IsZero() {
		return []recordrelations.CalendarRow{calendarRow(name, loc, minuteNumber(rc.nowUTC().In(loc)))}, nil
	}

	const day = 24 * 60
	first, last := int64(0), int64(day-1)
	if at := stringFilter(req, "time"); at != "" {
		parsed, err := time.Parse("15:04", at)
		if err != nil || parsed.Format("15:04") != at {
			return nil, nil
		}
		first = int64(parsed.Hour()*60 + parsed.Minute())
		last = first
	}
	date := stringFilter(req, "date")
	var out []recordrelations.CalendarRow
	begin, end := minuteNumber(rc.Clock.After.In(loc))/day, minuteNumber(rc.Clock.Until.In(loc))/day
	// A skipped minute is due after it, which can be on the next day.
	for d := begin - 1; d <= end; d++ {
		if date != "" && time.Unix(d*day*60, 0).UTC().Format(time.DateOnly) != date {
			continue
		}
		for m := first; m <= last; m++ {
			due := MinuteDue(loc, d*day+m)
			if due.After(rc.Clock.After) && !due.After(rc.Clock.Until) {
				out = append(out, calendarRow(name, loc, d*day+m))
			}
		}
	}
	return out, nil
}

func calendarRow(zone string, loc *time.Location, number int64) recordrelations.CalendarRow {
	wall := time.Unix(number*60, 0).UTC()
	weekday := int64(0)
	if day := wall.Weekday(); day >= time.Monday && day <= time.Friday {
		weekday = 1
	}
	return recordrelations.CalendarRow{
		Seq:       number,
		Epoch:     zone,
		Date:      wall.Format(time.DateOnly),
		Time:      wall.Format("15:04"),
		Weekday:   strings.ToLower(wall.Weekday().String()),
		IsWeekday: weekday,
		At:        MinuteDue(loc, number).UTC().Format(time.RFC3339),
		Zone:      zone,
	}
}
