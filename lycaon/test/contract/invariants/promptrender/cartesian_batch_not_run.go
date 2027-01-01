package promptrender

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// runBatchNotRunMatrix crosses a call that never started with what kept it
// from starting, for one reader of each profile. Only a worker has an
// instruction waiting.
func runBatchNotRunMatrix(ctx context.Context, s *Stock, formatter *guidance.StaticRejectFormatter, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	seen := map[string]bool{}
	for _, cell := range cells {
		key := cell.Role + "|" + cell.ProfileID
		if cell.IsBoundary || seen[key] || len(cell.Auth.Offered) == 0 {
			continue
		}
		seen[key] = true
		for _, cause := range []string{"", "workflow_unread", "run_stopped", "instruction_waiting"} {
			if cause == "instruction_waiting" && cell.Role != oar.SessionRoleWorker {
				continue
			}
			rendered, err := formatter.Format(ctx, policycode.ToolBatchNotRun.String(), map[string]any{
				"tool":                cell.Auth.Offered[0],
				"workflow_unread":     cause == "workflow_unread",
				"run_stopped":         cause == "run_stopped",
				"instruction_waiting": cause == "instruction_waiting",
			})
			if err != nil {
				return fmt.Errorf("format %s: %w", policycode.ToolBatchNotRun, err)
			}
			sum.OARRuleEvalCount++
			label := fmt.Sprintf("oar/%s:cause=%s (%s)", policycode.ToolBatchNotRun, cause, cell.Label)
			viols := checkClaimsOnce(s, label, rendered, cell.Auth, cell.Mode, cell.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, false)
			sum.Violations = append(sum.Violations, viols...)
			sum.CoordinatingReadOnlyViolations = append(sum.CoordinatingReadOnlyViolations, checkCoordinatingReadOnlyCellRender(label, rendered, cell, viols)...)
		}
	}
	return nil
}
