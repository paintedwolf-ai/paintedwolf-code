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
	ny, err := time.LoadLocation("America/New_York")
	testutil.FailErr(t, "load America/New_York", err)
	springBefore := time.Date(2026, 3, 7, 12, 0, 0, 0, ny)
	springAfter := time.Date(2026, 3, 8, 12, 0, 0, 0, ny)
	fallBefore := time.Date(2026, 10, 31, 12, 0, 0, 0, ny)
	fallAfter := time.Date(2026, 11, 1, 12, 0, 0, 0, ny)
	fallAmbigEDT := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC).In(ny)
	fallAmbigEST := time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC).In(ny)

	for _, tc := range []struct {
		name    string
		adjust  bool
		base    time.Time
		expr    string
		want    time.Time
		wantErr bool
	}{
		{name: "parse_10000000000_seconds", base: now, expr: "10000000000 seconds", want: time.Unix(now.Unix()+10_000_000_000, 0).UTC()},
		{name: "parse_100000_days", base: now, expr: "100000 days", want: now.AddDate(0, 0, 100_000)},
		{name: "parse_near_max_year_days", base: now, expr: "364500000 days", want: now.AddDate(0, 0, 364_500_000)},
		{name: "parse_large_hours_overflow", base: now, expr: "3000000000000000 hours", wantErr: true},
		{name: "parse_large_weeks_int64_overflow", base: now, expr: "2000000000000000000 weeks", wantErr: true},
		{name: "parse_combined_seconds_overflow", base: now, expr: "5000000000000000000 seconds 5000000000000000000 seconds", wantErr: true},
		{name: "parse_two_max_int64_seconds_wrap_small", base: now, expr: "9223372036854775807 seconds 9223372036854775807 seconds", wantErr: true},
		{name: "parse_two_max_int64_plus_three_seconds_wrap_small", base: now, expr: "9223372036854775807 seconds 9223372036854775807 seconds 3 seconds", wantErr: true},
		{name: "parse_large_weeks_range_overflow", base: now, expr: "1000000000000000 weeks", wantErr: true},
		{name: "parse_large_days_range_overflow", base: now, expr: "1000000000000000 days", wantErr: true},
		{name: "parse_large_years_range_overflow", base: now, expr: "1000000000000000 years", wantErr: true},
		{name: "adjust_100000_days", adjust: true, base: now, expr: "+100000d", want: now.AddDate(0, 0, 100_000)},
		{name: "adjust_max_int64_days_overflow", adjust: true, base: now, expr: "+9223372036854775807d", wantErr: true},
		{name: "adjust_large_weeks_overflow", adjust: true, base: now, expr: "+2000000000000000000w", wantErr: true},
		{name: "adjust_large_years_overflow", adjust: true, base: now, expr: "+1000000000000000y", wantErr: true},
		{name: "adjust_set_huge_year_overflow", adjust: true, base: now, expr: "1000000000y", wantErr: true},
		// America/New_York DST transitions: both macOS BSD date -v (+/-24H) and GNU date -d (+/-24 hours) add elapsed time.
		{name: "adjust_ny_spring_plus_24h", adjust: true, base: springBefore, expr: "+24H", want: time.Date(2026, 3, 8, 13, 0, 0, 0, ny)},
		{name: "adjust_ny_spring_minus_24h", adjust: true, base: springAfter, expr: "-24H", want: time.Date(2026, 3, 7, 11, 0, 0, 0, ny)},
		{name: "adjust_ny_fall_plus_24h", adjust: true, base: fallBefore, expr: "+24H", want: time.Date(2026, 11, 1, 11, 0, 0, 0, ny)},
		{name: "adjust_ny_fall_minus_24h", adjust: true, base: fallAfter, expr: "-24H", want: time.Date(2026, 10, 31, 13, 0, 0, 0, ny)},
		{name: "parse_ny_spring_plus_24h", base: springBefore, expr: "24 hours", want: time.Date(2026, 3, 8, 13, 0, 0, 0, ny)},
		{name: "parse_ny_spring_minus_24h", base: springAfter, expr: "24 hours ago", want: time.Date(2026, 3, 7, 11, 0, 0, 0, ny)},
		{name: "parse_ny_fall_plus_24h", base: fallBefore, expr: "24 hours", want: time.Date(2026, 11, 1, 11, 0, 0, 0, ny)},
		{name: "parse_ny_fall_minus_24h", base: fallAfter, expr: "24 hours ago", want: time.Date(2026, 10, 31, 13, 0, 0, 0, ny)},
		// Ambiguous fall-back wall clock (01:30 EDT = 05:30Z vs 01:30 EST = 06:30Z):
		// elapsed time (+1H) advances each instant by 1 hour; calendar (+1d) preserves 01:30 local time.
		{name: "adjust_ny_ambig_edt_plus_1h", adjust: true, base: fallAmbigEDT, expr: "+1H", want: time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC)},
		{name: "adjust_ny_ambig_est_plus_1h", adjust: true, base: fallAmbigEST, expr: "+1H", want: time.Date(2026, 11, 1, 7, 30, 0, 0, time.UTC)},
		{name: "parse_ny_ambig_edt_plus_1h", base: fallAmbigEDT, expr: "1 hour", want: time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC)},
		{name: "parse_ny_ambig_est_plus_1h", base: fallAmbigEST, expr: "1 hour", want: time.Date(2026, 11, 1, 7, 30, 0, 0, time.UTC)},
		{name: "adjust_ny_ambig_edt_plus_1d_calendar", adjust: true, base: fallAmbigEDT, expr: "+1d", want: time.Date(2026, 11, 2, 1, 30, 0, 0, ny)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				got time.Time
				err error
			)
			if tc.adjust {
				got, err = Adjust(tc.base, tc.expr)
			} else {
				got, err = Parse(tc.expr, tc.base, tc.base.Location())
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
