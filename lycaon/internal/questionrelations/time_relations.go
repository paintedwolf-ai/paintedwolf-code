package questionrelations

import (
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/watch"
)

// CalendarEpoch is the constant epoch for the generated calendar relation.
const CalendarEpoch = "calendar-v1"

// ReadElapsed returns the single row of a one-shot read, in which no time passes.
func ReadElapsed() []recordrelations.ElapsedRow {
	return []recordrelations.ElapsedRow{{Ms: 0}}
}

// resolveZone resolves the requested IANA zone. The host's own zone answers for
// Local and when none is named; a host that does not name it needs the reader to.
func resolveZone(requested, hostZone string) (*time.Location, error) {
	zone := strings.TrimSpace(requested)
	if zone == "" || strings.EqualFold(zone, "Local") {
		zone = strings.TrimSpace(hostZone)
	}
	if zone == "" {
		return nil, &recordrelations.FilterRequiredError{Relation: recordrelations.Calendar, Column: "zone"}
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return nil, fmt.Errorf("unknown time zone %q", zone)
	}
	return loc, nil
}

// ReadCalendar serves one-shot reads of the calendar relation: returns the
// current local minute's row in the requested (or default) zone.
func ReadCalendar(rc ReaderContext, req recordrelations.Request) ([]recordrelations.CalendarRow, error) {
	loc, err := resolveZone(stringFilter(req, "zone"), rc.DefaultZone)
	if err != nil {
		return nil, err
	}
	nowLocal := rc.nowUTC().In(loc)
	y, m, d := nowLocal.Date()
	hh, mm := nowLocal.Hour(), nowLocal.Minute()
	dueUTC := watch.ResolveLocalWallMinute(loc, y, m, d, hh, mm)
	return []recordrelations.CalendarRow{
		buildCalendarRow(y, m, d, hh, mm, dueUTC, loc.String()),
	}, nil
}

func buildCalendarRow(year int, month time.Month, day, hour, minute int, dueUTC time.Time, zoneName string) recordrelations.CalendarRow {
	wallUTC := time.Date(year, month, day, hour, minute, 0, 0, time.UTC)
	seq := wallUTC.Unix() / 60
	wd := wallUTC.Weekday()
	isWeekday := int64(0)
	if wd >= time.Monday && wd <= time.Friday {
		isWeekday = 1
	}
	return recordrelations.CalendarRow{
		Seq:       seq,
		Epoch:     CalendarEpoch,
		Date:      fmt.Sprintf("%04d-%02d-%02d", year, int(month), day),
		Time:      fmt.Sprintf("%02d:%02d", hour, minute),
		Weekday:   strings.ToLower(wd.String()),
		IsWeekday: isWeekday,
		At:        dueUTC.UTC().Format(time.RFC3339),
		Zone:      zoneName,
	}
}
