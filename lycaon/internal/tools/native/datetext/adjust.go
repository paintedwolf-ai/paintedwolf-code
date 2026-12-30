package datetext

import (
	"strconv"
	"strings"
	"time"
)

// Adjust applies one date -v adjustment: [+|-]N followed by y, m, w, d, H, M
// or S, or [+|-] followed by a weekday or month name. A sign moves the field
// by N (a weekday or month name moves forward or back to the next one, and
// stays when already there); no sign sets it. Moving by months keeps the day
// within the target month.
func Adjust(t time.Time, spec string) (time.Time, error) {
	sign := 0
	rest := spec
	switch {
	case strings.HasPrefix(rest, "+"):
		sign, rest = 1, rest[1:]
	case strings.HasPrefix(rest, "-"):
		sign, rest = -1, rest[1:]
	}
	if rest == "" {
		return time.Time{}, ErrInvalid
	}
	if isLetter(lowerByte(rest[0])) {
		return adjustName(t, sign, strings.ToLower(rest))
	}
	digits := strings.TrimRight(rest, "ymwdHMS")
	if len(rest)-len(digits) != 1 || digits == "" {
		return time.Time{}, ErrInvalid
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n < 0 {
		return time.Time{}, ErrInvalid
	}
	unit := rest[len(rest)-1]
	if sign == 0 {
		return setField(t, unit, n)
	}
	return moveField(t, unit, int64(sign)*n)
}

func moveField(t time.Time, unitByte byte, n int64) (time.Time, error) {
	var u unit
	switch unitByte {
	case 'y':
		u = unit{years: 1}
	case 'm':
		u = unit{months: 1}
	case 'w':
		u = unit{days: 7}
	case 'd':
		u = unit{days: 1}
	case 'H':
		u = unit{seconds: 3600}
	case 'M':
		u = unit{seconds: 60}
	case 'S':
		u = unit{seconds: 1}
	default:
		return time.Time{}, ErrInvalid
	}
	rel, err := u.scale(n)
	if err != nil {
		return time.Time{}, err
	}
	if unitByte == 'H' || unitByte == 'M' || unitByte == 'S' {
		return addElapsedSeconds(t, rel.seconds)
	}
	y, m, d := t.Date()
	h, mi, s := t.Clock()
	return applyRelative(y, m, d, h, mi, s, t.Nanosecond(), t.Location(), rel, unitByte == 'm')
}

// setField sets one field; a year below 69 is 20YY and below 100 is 19YY.
func setField(t time.Time, unit byte, n int64) (time.Time, error) {
	y, m, d := t.Date()
	h, mi, s := t.Clock()
	ns, loc := t.Nanosecond(), t.Location()
	switch unit {
	case 'y':
		if n < 100 {
			n = fullYear(n, 2)
		}
		if err := checkCalendarYear(n); err != nil {
			return time.Time{}, err
		}
		y = int(n)
	case 'm':
		if n < 1 || n > 12 {
			return time.Time{}, ErrInvalid
		}
		m = time.Month(n)
	case 'd':
		if n < 1 || n > 31 {
			return time.Time{}, ErrInvalid
		}
		d = int(n)
	case 'H':
		if n > 23 {
			return time.Time{}, ErrInvalid
		}
		h = int(n)
	case 'M':
		if n > 59 {
			return time.Time{}, ErrInvalid
		}
		mi = int(n)
	case 'S':
		if n > 60 {
			return time.Time{}, ErrInvalid
		}
		s = int(n)
	default:
		return time.Time{}, ErrInvalid
	}
	return applyRelative(y, m, d, h, mi, s, ns, loc, relative{}, false)
}

// adjustName moves to a named weekday or month. Without a sign a weekday is
// that day of the current Sunday-first week and a month is set in place.
func adjustName(t time.Time, sign int, name string) (time.Time, error) {
	_, m, _ := t.Date()
	if wd, ok := lookupWeekday(name); ok {
		shift := int(wd) - int(t.Weekday())
		switch {
		case sign > 0:
			shift = (shift + 7) % 7
		case sign < 0:
			shift = -((-shift + 7) % 7)
		}
		return moveField(t, 'd', int64(shift))
	}
	month := lookupMonth(name)
	if month == 0 {
		return time.Time{}, ErrInvalid
	}
	shift := int(month) - int(m)
	switch {
	case sign > 0:
		shift = (shift + 12) % 12
	case sign < 0:
		shift = -((-shift + 12) % 12)
	}
	return moveField(t, 'm', int64(shift))
}
