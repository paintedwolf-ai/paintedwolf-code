//go:build !race

package promptrender_test

import (
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/promptrender"
	"github.com/paintedwolf-ai/snib/snibtest"
)

// The prompt-render family runs in its own test binary: its render matrix and
// the Go-source families together exceed one package's memory budget.
func TestPromptRenderInvariants(t *testing.T) {
	t.Parallel()
	corpus, err := invariants.Shared()
	contractcheck.FailErr(t, "invariants.Shared failed", err)
	rec := invariants.NewEvidenceRecorder("promptrender", "github.com/lycaon/lycaon/test/contract/invariants/promptrender", promptrender.Family)
	t.Cleanup(func() {
		exitCode := 0
		if t.Failed() {
			exitCode = 1
		}
		if err := rec.WriteIfEnabled(exitCode, false); err != nil {
			t.Errorf("write promptrender invariant evidence: %v", err)
		}
	})
	for _, rule := range promptrender.Family.Invariants {
		t.Run(rule.Name, func(t *testing.T) {
			t.Parallel()
			res := invariants.Evaluate(corpus, snibtest.Rule(t, promptrender.Family, rule.Name))
			rec.RecordResult(promptrender.Family.Name, rule.Name, res)
			if res.Failed() {
				t.Error(res.String())
			}
		})
	}
}
