package datetext

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestParsePreservesNegativeZeroSign(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	gotEpoch, err := Parse("@-0.5", now, time.UTC)
	testutil.FailErr(t, "parse @-0.5", err)
	wantEpoch := time.Unix(0, -500_000_000).UTC()
	if !gotEpoch.Equal(wantEpoch) {
		t.Fatalf("@-0.5 = %s, want %s", gotEpoch.Format(time.RFC3339Nano), wantEpoch.Format(time.RFC3339Nano))
	}

	gotZone, err := Parse("2026-01-01 12:00 -00:30", now, time.UTC)
	testutil.FailErr(t, "parse -00:30 zone", err)
	wantZone := time.Date(2026, 1, 1, 12, 30, 0, 0, time.UTC)
	if !gotZone.Equal(wantZone) {
		t.Fatalf("2026-01-01 12:00 -00:30 = %s, want %s", gotZone.Format(time.RFC3339), wantZone.Format(time.RFC3339))
	}
}

func TestParseLargeSecondOffsetDoesNotOverflow(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		adjust  bool
		expr    string
		want    time.Time
		wantErr bool
	}{
		{name: "parse_10000000000_seconds", expr: "10000000000 seconds", want: time.Unix(now.Unix()+10_000_000_000, 0).UTC()},
		{name: "parse_100000_days", expr: "100000 days", want: now.AddDate(0, 0, 100_000)},
		{name: "parse_large_hours_overflow", expr: "3000000000000000 hours", wantErr: true},
		{name: "parse_large_weeks_int64_overflow", expr: "2000000000000000000 weeks", wantErr: true},
		{name: "parse_combined_seconds_overflow", expr: "5000000000000000000 seconds 5000000000000000000 seconds", wantErr: true},
		{name: "parse_large_weeks_range_overflow", expr: "1000000000000000 weeks", wantErr: true},
		{name: "parse_large_days_range_overflow", expr: "1000000000000000 days", wantErr: true},
		{name: "parse_large_years_range_overflow", expr: "1000000000000000 years", wantErr: true},
		{name: "adjust_100000_days", adjust: true, expr: "+100000d", want: now.AddDate(0, 0, 100_000)},
		{name: "adjust_max_int64_days_overflow", adjust: true, expr: "+9223372036854775807d", wantErr: true},
		{name: "adjust_large_weeks_overflow", adjust: true, expr: "+2000000000000000000w", wantErr: true},
		{name: "adjust_large_years_overflow", adjust: true, expr: "+1000000000000000y", wantErr: true},
		{name: "adjust_set_huge_year_overflow", adjust: true, expr: "1000000000y", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				got time.Time
				err error
			)
			if tc.adjust {
				got, err = Adjust(now, tc.expr)
			} else {
				got, err = Parse(tc.expr, now, time.UTC)
			}
			if tc.wantErr {
				if err == nil {
					t.Fatalf("%q unexpectedly succeeded with %s; want overflow refusal", tc.expr, got.Format(time.RFC3339))
				}
				return
			}
			testutil.FailErr(t, tc.expr, err)
			if !got.Equal(tc.want) {
				t.Fatalf("%q = %s, want %s", tc.expr, got.Format(time.RFC3339), tc.want.Format(time.RFC3339))
			}
		})
	}
}
