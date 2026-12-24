package questionrelations

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/watch"
)

// CalendarEpoch is the constant epoch for the generated calendar relation.
const CalendarEpoch = "calendar-v1"

// MaxCalendarTimeLiterals is the maximum number of HH:MM literals admitted in
// a calendar subscription's time IN (...) constraint.
const MaxCalendarTimeLiterals = 8

// CalendarRefusalReason names the typed refusal reasons for calendar shape and
// schedulability checks.
type CalendarRefusalReason string

const (
	RefusalTimeShape CalendarRefusalReason = "time_shape"
	RefusalNeverDue  CalendarRefusalReason = "never_due"
)

// CalendarRefusalError is returned when a calendar subscription violates shape
// or can never come due within its horizon.
type CalendarRefusalError struct {
	Reason     CalendarRefusalReason
	Message    string
	Suggestion string
}

func (e *CalendarRefusalError) Error() string {
	return fmt.Sprintf("calendar refusal (%s): %s", e.Reason, e.Message)
}

// ReadElapsed returns the single subscription-scoped elapsed row. In a one-shot
// read (rc.ElapsedSince is zero), ms is 0.
func ReadElapsed(rc ReaderContext) []recordrelations.ElapsedRow {
	var ms int64
	if !rc.ElapsedSince.IsZero() {
		ms = max(int64(0), rc.nowUTC().Sub(rc.ElapsedSince.UTC()).Milliseconds())
	}
	return []recordrelations.ElapsedRow{{Ms: ms}}
}

// CalendarQueryShape describes the analyzed predicates on a calendar
// subscription for shape validation and day-first generation.
type CalendarQueryShape struct {
	Mode              string   // must be "occurrence"
	Zones             []string // at most 1 equality; empty resolves host zone at registration
	Times             []string // equality or IN over 1..8 HH:MM literals
	TimeHasRange      bool
	TimeUnconstrained bool
	DateFilter        func(date string) bool
	WeekdayFilter     func(weekday string, isWeekday bool) bool
}

// ResolveStoredZone resolves a zone name at subscription registration time.
// Empty or "Local" falls back to UTC, and the returned IANA name is stored so
// a later host timezone change does not move a registered schedule.
func ResolveStoredZone(requested, hostZone string) (string, *time.Location, error) {
	z := strings.TrimSpace(requested)
	if z == "" {
		z = strings.TrimSpace(hostZone)
	}
	if z == "" || strings.EqualFold(z, "Local") {
		return "UTC", time.UTC, nil
	}
	loc, err := time.LoadLocation(z)
	if err != nil {
		return "", nil, &CalendarRefusalError{
			Reason:  RefusalTimeShape,
			Message: fmt.Sprintf("unknown IANA time zone %q", z),
		}
	}
	name := loc.String()
	return name, loc, nil
}

// ValidateCalendarShape checks SD22 section 2g's calendar shape rules.
func ValidateCalendarShape(shape CalendarQueryShape, hostZone string) (string, *time.Location, []calendarHM, error) {
	if shape.Mode != "occurrence" {
		return "", nil, nil, &CalendarRefusalError{
			Reason:  RefusalTimeShape,
			Message: "calendar subscriptions require occurrence mode (--new)",
		}
	}
	if len(shape.Zones) > 1 {
		return "", nil, nil, &CalendarRefusalError{
			Reason:  RefusalTimeShape,
			Message: "calendar accepts at most one zone equality",
		}
	}
	if shape.TimeHasRange || shape.TimeUnconstrained || len(shape.Times) == 0 {
		return "", nil, nil, &CalendarRefusalError{
			Reason:     RefusalTimeShape,
			Message:    "calendar requires time equality or IN over at most 8 HH:MM literals",
			Suggestion: `subscribe --repeat "$db/records.db" "SELECT ms FROM elapsed WHERE ms >= 60000"`,
		}
	}
	if len(shape.Times) > MaxCalendarTimeLiterals {
		return "", nil, nil, &CalendarRefusalError{
			Reason:  RefusalTimeShape,
			Message: fmt.Sprintf("calendar time IN accepts at most %d literals, got %d", MaxCalendarTimeLiterals, len(shape.Times)),
		}
	}
	reqZone := ""
	if len(shape.Zones) == 1 {
		reqZone = shape.Zones[0]
	}
	zoneName, loc, err := ResolveStoredZone(reqZone, hostZone)
	if err != nil {
		return "", nil, nil, err
	}
	hms := make([]calendarHM, 0, len(shape.Times))
	seen := map[calendarHM]bool{}
	for _, raw := range shape.Times {
		hm, err := parseCalendarHM(raw)
		if err != nil {
			return "", nil, nil, &CalendarRefusalError{
				Reason:  RefusalTimeShape,
				Message: err.Error(),
			}
		}
		if !seen[hm] {
			seen[hm] = true
			hms = append(hms, hm)
		}
	}
	sort.Slice(hms, func(i, j int) bool {
		if hms[i].h != hms[j].h {
			return hms[i].h < hms[j].h
		}
		return hms[i].m < hms[j].m
	})
	return zoneName, loc, hms, nil
}

type calendarHM struct {
	h, m int
}

func parseCalendarHM(raw string) (calendarHM, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) != 5 || raw[2] != ':' {
		return calendarHM{}, fmt.Errorf("invalid calendar time %q, expected HH:MM", raw)
	}
	hh, errH := strconv.Atoi(raw[:2])
	mm, errM := strconv.Atoi(raw[3:])
	if errH != nil || errM != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return calendarHM{}, fmt.Errorf("invalid calendar time %q, expected HH:MM", raw)
	}
	return calendarHM{h: hh, m: mm}, nil
}

// CalendarDueRow pairs a generated calendar row with its resolved UTC instant.
type CalendarDueRow struct {
	Row   recordrelations.CalendarRow
	DueAt time.Time
}

// GenerateCalendarOccurrences generates calendar occurrences strictly after
// `after` and not after `horizon` (up to `maxDays` days, default 400).
// Generation is day-first (date/weekday/is_weekday checked before minutes),
// maps each minute via watch.ResolveLocalWallMinute, and coalesces rows that
// share one due instant (e.g., a spring-forward gap) into one fire carrying
// the highest seq.
func GenerateCalendarOccurrences(shape CalendarQueryShape, storedZone string, after, horizon time.Time, maxDays int) ([]CalendarDueRow, error) {
	zoneName, loc, hms, err := ValidateCalendarShape(shape, storedZone)
	if err != nil {
		return nil, err
	}
	if maxDays <= 0 {
		maxDays = 400
	}
	afterUTC := after.UTC()
	horizonUTC := horizon.UTC()
	if horizonUTC.IsZero() {
		horizonUTC = afterUTC.AddDate(0, 0, maxDays)
	}

	startLocal := afterUTC.In(loc)
	startDay := time.Date(startLocal.Year(), startLocal.Month(), startLocal.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1)

	byInstant := map[int64]CalendarDueRow{}
	for d := 0; d <= maxDays+2; d++ {
		dayUTC := startDay.AddDate(0, 0, d)
		dateStr := dayUTC.Format("2006-01-02")
		wd := dayUTC.Weekday()
		wdStr := strings.ToLower(wd.String())
		isWeekday := wd >= time.Monday && wd <= time.Friday

		if shape.DateFilter != nil && !shape.DateFilter(dateStr) {
			continue
		}
		if shape.WeekdayFilter != nil && !shape.WeekdayFilter(wdStr, isWeekday) {
			continue
		}
		for _, hm := range hms {
			dueUTC := watch.ResolveLocalWallMinute(loc, dayUTC.Year(), dayUTC.Month(), dayUTC.Day(), hm.h, hm.m)
			if !dueUTC.After(afterUTC) || dueUTC.After(horizonUTC) {
				continue
			}
			row := buildCalendarRow(dayUTC.Year(), dayUTC.Month(), dayUTC.Day(), hm.h, hm.m, dueUTC, zoneName)
			key := dueUTC.Unix()
			if existing, exists := byInstant[key]; !exists || row.Seq > existing.Row.Seq {
				byInstant[key] = CalendarDueRow{Row: row, DueAt: dueUTC}
			}
		}
	}

	out := make([]CalendarDueRow, 0, len(byInstant))
	for _, entry := range byInstant {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].DueAt.Equal(out[j].DueAt) {
			return out[i].DueAt.Before(out[j].DueAt)
		}
		return out[i].Row.Seq < out[j].Row.Seq
	})
	return out, nil
}

// CheckCalendarEverDue validates shape and verifies at least one row comes due
// before horizon (or within 400 days when horizon is zero), refusing otherwise
// with RefusalNeverDue.
func CheckCalendarEverDue(shape CalendarQueryShape, storedZone string, after, horizon time.Time) (CalendarDueRow, error) {
	rows, err := GenerateCalendarOccurrences(shape, storedZone, after, horizon, 400)
	if err != nil {
		return CalendarDueRow{}, err
	}
	if len(rows) == 0 {
		return CalendarDueRow{}, &CalendarRefusalError{
			Reason:  RefusalNeverDue,
			Message: "calendar schedule has no due occurrence within its horizon",
		}
	}
	return rows[0], nil
}

// ReadCalendar serves one-shot reads of the calendar relation: returns the
// current local minute's row in the requested (or default) zone.
func ReadCalendar(rc ReaderContext, req recordrelations.Request) ([]recordrelations.CalendarRow, error) {
	reqZone := stringFilter(req, "zone")
	zoneName, loc, err := ResolveStoredZone(reqZone, rc.DefaultZone)
	if err != nil {
		var refErr *CalendarRefusalError
		if errors.As(err, &refErr) {
			return nil, refErr
		}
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
