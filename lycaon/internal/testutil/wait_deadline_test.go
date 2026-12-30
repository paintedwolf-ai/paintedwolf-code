package testutil

import (
	"flag"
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

func TestSuiteDeadlineUsesBinaryTimeoutAndReportLead(t *testing.T) {
	started := time.Unix(1_000, 0)
	got, ok := suiteDeadlineFrom(started, 5*time.Minute, "2")
	want := started.Add(5*time.Minute - 2*time.Second)
	if !ok || !got.Equal(want) {
		t.Fatalf("suiteDeadlineFrom = %v, %v, want %v, true", got, ok, want)
	}
	if _, ok := suiteDeadlineFrom(started, 0, "2"); ok {
		t.Fatal("zero timeout reported a suite deadline")
	}
	gotMalformed, ok := suiteDeadlineFrom(started, time.Minute, "bad")
	if !ok || !gotMalformed.Equal(started.Add(time.Minute)) {
		t.Fatalf("malformed lead = %v, %v, want %v, true", gotMalformed, ok, started.Add(time.Minute))
	}
}

func TestBinaryTestTimeoutReadsParsedFlagSet(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		want   time.Duration
		wantOK bool
	}{
		{"positive", []string{"-test.timeout=90s"}, 90 * time.Second, true},
		{"explicit_zero", []string{"-test.timeout=0"}, 0, false},
		{"default_zero", nil, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			fs.Duration("test.timeout", 0, "")
			if err := fs.Parse(tc.args); err != nil {
				t.Fatalf("parse flags %v: %v", tc.args, err)
			}
			got, ok := binaryTestTimeout(fs, nil)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("binaryTestTimeout(parsed %v) = %v, %v, want %v, %v", tc.args, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestBinaryTestTimeoutParsesUnparsedArgs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		want   time.Duration
		wantOK bool
	}{
		{"equals", []string{"-test.timeout=90s"}, 90 * time.Second, true},
		{"separate", []string{"-test.v", "-test.timeout", "2m"}, 2 * time.Minute, true},
		{"zero", []string{"-test.timeout=0"}, 0, false},
		{"missing", []string{"-test.v"}, 0, false},
		{"after_double_dash", []string{"--", "-test.timeout=90s"}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := binaryTestTimeout(nil, tc.args)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("binaryTestTimeout(%v) = %v, %v, want %v, %v", tc.args, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}
