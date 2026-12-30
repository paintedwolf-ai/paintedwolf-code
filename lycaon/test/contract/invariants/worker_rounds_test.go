package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestWorkerRoundEvidenceFollowsEmbeddedFields(t *testing.T) {
	rule := invariantstest.Rule(t, forbiddencalls.Family, "worker-round-change-evidence")
	for name, field := range map[string]string{"round": "r", "other": "other"} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{
				"lycaon/go.mod": "module github.com/lycaon/lycaon\n\ngo 1.26\n",
				"lycaon/internal/workerrecords/round.go": `package workerrecords
type Round struct { CheckpointID string }
func (r Round) Changed() bool { return r.CheckpointID != "" }
`,
				"lycaon/internal/consumer/history.go": `package consumer
import records "github.com/lycaon/lycaon/internal/workerrecords"
type row struct{ records.Round }
type review struct{ CheckpointID string }
func read(r *row, other review) string {
	return ` + field + `.CheckpointID
}
`,
			}
			result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
			if name == "other" {
				invariantstest.Expect(t, result, invariantstest.Passes, 0)
				return
			}
			invariantstest.Expect(t, result, invariantstest.Violates, 0)
			invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/consumer/history.go", 6, 11, invariants.ID{Call: "check", Finding: "violation", Key: "internal/consumer/history.go:read"})
		})
	}
}
