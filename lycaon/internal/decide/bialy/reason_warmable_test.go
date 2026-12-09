package bialy_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/decide/bialy"
)

func TestReasonWarmableExcludesConfigurationsThatCannotRun(t *testing.T) {
	if !bialy.Reason("").Warmable() {
		t.Fatal("a ready engine must be warmable")
	}
	for _, reason := range bialy.AllReasons() {
		unrunnable := reason == bialy.ReasonDisabled || reason == bialy.ReasonBinaryMissing
		if reason.Warmable() == unrunnable {
			t.Errorf("%q warmable=%v", reason, reason.Warmable())
		}
	}
	if bialy.Reason("undeclared").Warmable() {
		t.Fatal("an undeclared reason must not be warmed")
	}
}
