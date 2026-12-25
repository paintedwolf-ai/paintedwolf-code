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

// ReadElapsed returns the single subscription-scoped elapsed row. In a one-shot
// read (rc.ElapsedSince is zero), ms is 0.
func ReadElapsed(rc ReaderContext) []recordrelations.ElapsedRow {
	var ms int64
	if !rc.ElapsedSince.IsZero() {
		ms = max(int64(0), rc.nowUTC().Sub(rc.ElapsedSince.UTC()).Milliseconds())
	}
	return []recordrelations.ElapsedRow{{Ms: ms}}
}

// resolveZone resolves the requested IANA zone, or the host's when none is named.
// An unnamed or local zone is UTC.
func resolveZone(requested, hostZone string) (string, *time.Location, error) {
	z := strings.TrimSpace(requested)
	if z == "" {
		z = strings.TrimSpace(hostZone)
	}
	if z == "" || strings.EqualFold(z, "Local") {
		return "UTC", time.UTC, nil
	}
	loc, err := time.LoadLocation(z)
	if err != nil {
		return "", nil, fmt.Errorf("unknown time zone %q", z)
	}
	name := loc.String()
	return name, loc, nil
}

// ReadCalendar serves one-shot reads of the calendar relation: returns the
// current local minute's row in the requested (or default) zone.
func ReadCalendar(rc ReaderContext, req recordrelations.Request) ([]recordrelations.CalendarRow, error) {
	reqZone := stringFilter(req, "zone")
	zoneName, loc, err := resolveZone(reqZone, rc.DefaultZone)
	if err != nil {
		return nil, err
	}
	nowLocal := rc.nowUTC().In(loc)
	y, m, d := nowLocal.Date()
	hh, mm := nowLocal.Hour(), nowLocal.Minute()
	dueUTC := watch.ResolveLocalWallMinute(loc, y, m, d, hh, mm)
	return []recordrelations.CalendarRow{
		buildCalendarRow(y, m, d, hh, mm, dueUTC, zoneName),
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
