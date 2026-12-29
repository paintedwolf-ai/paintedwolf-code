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
	got, err := Parse("10000000000 seconds", now, time.UTC)
	testutil.FailErr(t, "parse 10000000000 seconds", err)
	want := time.Unix(now.Unix()+10_000_000_000, 0).UTC()
	if !got.Equal(want) {
		t.Fatalf("10000000000 seconds = %s, want %s", got.Format(time.RFC3339), want.Format(time.RFC3339))
	}
	for _, expr := range []string{
		"3000000000000000 hours",
		"2000000000000000000 weeks",
		"5000000000000000000 seconds 5000000000000000000 seconds",
	} {
		if _, err := Parse(expr, now, time.UTC); err == nil {
			t.Fatalf("Parse(%q) unexpectedly succeeded; want overflow refusal", expr)
		}
	}
}
