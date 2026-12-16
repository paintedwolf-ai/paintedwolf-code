package await

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
)

func TestEveryOutcomeDeclaresWhetherItFailed(t *testing.T) {
	outcomes, err := enumvalues.Of[Outcome]()
	testutil.FailErr(t, "enumerate outcomes", err)
	if len(outcomeFailed) != len(outcomes) {
		t.Fatalf("failure table has %d rows for %d outcomes", len(outcomeFailed), len(outcomes))
	}
	failures := 0
	for _, outcome := range outcomes {
		failed, declared := outcomeFailed[outcome]
		if !declared {
			t.Errorf("outcome %q declares no failure", outcome)
		}
		if failed {
			failures++
		}
	}
	if failures == 0 || failures == len(outcomes) {
		t.Fatalf("declared outcomes must include both successes and failures, got %d of %d failing", failures, len(outcomes))
	}
	if !Outcome("undeclared").Failed() {
		t.Fatal("an undeclared outcome must read as a failure")
	}
}
