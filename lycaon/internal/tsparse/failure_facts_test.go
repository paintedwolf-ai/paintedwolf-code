package tsparse

import (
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
