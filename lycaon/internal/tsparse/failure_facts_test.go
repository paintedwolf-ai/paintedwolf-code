package tsparse

import (
	"context"
	"testing"

	"github.com/odvcencio/gotreesitter"
)

func TestFailureFactsSeparateCancellationFromTimeout(t *testing.T) {
	for _, reason := range []string{ReasonCanceled, ReasonDeadline, string(gotreesitter.ParseStopCancelled), string(gotreesitter.ParseStopTimeout)} {
		facts := (&Failure{Reason: reason}).Facts("parse")
		timedOut := reason == string(gotreesitter.ParseStopTimeout)
		if facts["parse_timed_out"] != timedOut || facts["parse_canceled"] != !timedOut {
			t.Errorf("%q: timed_out=%v canceled=%v", reason, facts["parse_timed_out"], facts["parse_canceled"])
		}
	}
}

// A stop is final when the text alone decides it.
func TestOnlyStopsThatTheTextDecidesAreFinal(t *testing.T) {
	for reason, final := range map[string]bool{
		ReasonPanic: true, ReasonParserError: true, ReasonQuery: true,
		string(gotreesitter.ParseStopInvariantViolation): true, string(gotreesitter.ParseStopNodeLimit): true,
		string(gotreesitter.ParseStopTimeout): false, string(gotreesitter.ParseStopMemoryBudget): false,
		ReasonCanceled: false, ReasonDeadline: false,
	} {
		if got := (&Failure{Reason: reason}).Final(); got != final {
			t.Errorf("%q: final = %t", reason, got)
		}
	}
	for source, final := range map[string]bool{"arena": true, "scratch": true, "runtime_heap": false, "runtime_sys": false, "hard_ceiling": false} {
		if got := (&Failure{Reason: string(gotreesitter.ParseStopMemoryBudget), ResourceSource: source}).Final(); got != final {
			t.Errorf("memory of %q: final = %t", source, got)
		}
	}
	if (&Failure{Reason: ReasonParserError, Cause: context.Canceled}).Final() {
		t.Error("the end of a request is taken for a fault of the text")
	}
}
