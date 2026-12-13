package messageclassifier_test

import (
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/messageclassifier"
)

func TestMessageClassifierInvariants(t *testing.T) {
	corpus, err := invariants.Shared()
	contractcheck.FailErr(t, "invariants.Shared failed", err)
	for _, rule := range messageclassifier.Family.Invariants {
		t.Run(rule.Name, func(t *testing.T) {
			if res := invariants.Evaluate(corpus, rule); res.Failed() {
				t.Error(res.String())
			}
		})
	}
}
