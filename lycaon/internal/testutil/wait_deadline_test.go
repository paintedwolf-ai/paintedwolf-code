package testutil

import (
	"testing"
	"time"
)

type deadlineTB struct {
	testing.TB
	deadline time.Time
	fatal    bool
}

func (d *deadlineTB) Helper() {}

func (d *deadlineTB) Deadline() (time.Time, bool) {
	return d.deadline, !d.deadline.IsZero()
}

func (d *deadlineTB) Fatalf(string, ...any) {
	d.fatal = true
}

func TestWaitDeadlineLeavesTheRunnersReportLeadBeforeTheTestDeadline(t *testing.T) {
	deadline := time.Unix(1_000, 0)
	for _, tc := range []struct {
		lead string
		want time.Time
	}{
		{"", deadline},
		{"2", deadline.Add(-2 * time.Second)},
		{"0.25", deadline.Add(-250 * time.Millisecond)},
	} {
		t.Run("lead="+tc.lead, func(t *testing.T) {
			t.Setenv(reportLeadEnv, tc.lead)
			tb := &deadlineTB{TB: t, deadline: deadline}
			got, ok := WaitDeadline(tb)
			if !ok || !got.Equal(tc.want) || tb.fatal {
				t.Fatalf("WaitDeadline = %v, %v (fatal %v), want %v, true", got, ok, tb.fatal, tc.want)
			}
		})
	}
}

func TestWaitDeadlineIsAbsentWithoutATestDeadline(t *testing.T) {
	t.Setenv(reportLeadEnv, "2")
	tb := &deadlineTB{TB: t}
	if timeout := WaitTimeout(tb); timeout != 0 || tb.fatal {
		t.Fatalf("unbounded wait timeout=%v fatal=%v", timeout, tb.fatal)
	}
	if _, ok := WaitDeadline(tb); ok {
		t.Fatal("a test without a deadline reported one")
	}
	if _, ok := WaitDeadline(struct{ testing.TB }{t}); ok {
		t.Fatal("a test helper with no deadline reported one")
	}
}

func TestWaitTimeoutRejectsExhaustedDeadline(t *testing.T) {
	tb := &deadlineTB{TB: t, deadline: time.Unix(0, 0)}
	if timeout := WaitTimeout(tb); timeout != 0 || !tb.fatal {
		t.Fatalf("exhausted wait timeout=%v fatal=%v", timeout, tb.fatal)
	}
}

func TestWaitDeadlineRejectsAMalformedLead(t *testing.T) {
	for _, lead := range []string{"soon", "-1", "NaN", "Inf", "1e300", "9223372036.854775808"} {
		t.Run(lead, func(t *testing.T) {
			t.Setenv(reportLeadEnv, lead)
			tb := &deadlineTB{TB: t, deadline: time.Unix(1_000, 0)}
			if _, ok := WaitDeadline(tb); ok || !tb.fatal {
				t.Fatalf("lead %q: ok %v, fatal %v", lead, ok, tb.fatal)
			}
		})
	}
}
