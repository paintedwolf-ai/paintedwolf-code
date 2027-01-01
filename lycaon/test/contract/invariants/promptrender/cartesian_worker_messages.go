package promptrender

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// selectRowCells keeps one cell for each state of the readers of a role that can
// make the named change of the session records.
func selectRowCells(cells []oarproducers.AuthCell, role, operation string) []oarproducers.AuthCell {
	var out []oarproducers.AuthCell
	seen := map[string]bool{}
	for _, c := range cells {
		if c.Role != role || c.IsBoundary {
			continue
		}
		if !writesRow(c.Auth.Reader, operation) {
			continue
		}
		canWrite := tools.CanCallTool(c.Reach, "write")
		canCmd := c.Reach.Status("command") == toolreach.Callable
		key := fmt.Sprintf("%s|%s|%s|%s|%s|%t|%t|%t",
			c.Role, c.SurfaceID, c.ProfileID, c.Mode, c.Posture, c.CoordinatingReadOnly, canWrite, canCmd)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, c)
	}
	return out
}

// workerMessageRows are the changes that carry a message between a worker and
// its coordinator, by the role that makes them.
var workerMessageRows = []struct{ role, operation string }{
	{"coordinator", "instructions_insert"},
	{"worker", "notes_insert"},
}

func runWorkerMessageBodyLimitMatrix(
	ctx context.Context,
	s *Stock,
	harness *oarproducers.Harness,
	cells []oarproducers.AuthCell,
	sum *CartesianSummary,
) error {
	for _, row := range workerMessageRows {
		roleCells := selectRowCells(cells, row.role, row.operation)
		if len(roleCells) == 0 {
			return fmt.Errorf("worker message body limit matrix: no %s cells can make %s", row.role, row.operation)
		}
		for _, cell := range roleCells {
			rej := toolrejection.WorkerMessageTooLarge("text", workerrecords.MaxMessageBodyBytes+1, workerrecords.MaxMessageBodyBytes)
			obs := harness.ObserveRejectedTool(ctx, cell, "command", nil, rej)
			lbl := fmt.Sprintf("oar/%s:%s:can_write=%t (%s)", policycode.WorkerMessageTooLarge.String(), row.operation, tools.CanCallTool(cell.Reach, "write"), cell.Label)
			if strings.TrimSpace(obs.HostActions) == "" {
				sum.Violations = append(sum.Violations, lbl+": empty rendered refusal")
				continue
			}
			if obs.RejectionField != "text" {
				sum.Violations = append(sum.Violations, fmt.Sprintf("%s: observation rejection_field=%q, want text", lbl, obs.RejectionField))
			}
			viols := checkClaimsOnce(s, lbl, obs.HostActions, cell.Auth, cell.Mode, cell.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, false)
			sum.Violations = append(sum.Violations, viols...)
			sum.CoordinatingReadOnlyViolations = append(sum.CoordinatingReadOnlyViolations, checkCoordinatingReadOnlyCellRender(lbl, obs.HostActions, cell, viols)...)
		}
	}
	return nil
}
