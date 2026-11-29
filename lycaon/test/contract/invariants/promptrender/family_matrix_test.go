//go:build !race

package promptrender_test

import (
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/promptrender"
)

// The prompt-render family runs in its own test binary: its render matrix and
// the Go-source families together exceed one package's memory budget.
func TestPromptRenderInvariants(t *testing.T) {
	t.Parallel()
	corpus, err := invariants.Shared()
	contractcheck.FailErr(t, "invariants.Shared failed", err)
	for _, rule := range promptrender.Family.Invariants {
		t.Run(rule.Name, func(t *testing.T) {
			t.Parallel()
			if res := invariants.Evaluate(corpus, rule); res.Failed() {
				t.Error(res.String())
			}
		})
	}
}
