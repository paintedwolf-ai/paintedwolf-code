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

func selectWorkerMessageLimitCells(cells []oarproducers.AuthCell, role, tool string) []oarproducers.AuthCell {
	var out []oarproducers.AuthCell
	seen := map[string]bool{}
	for _, c := range cells {
		if c.Role != role || c.IsBoundary {
			continue
		}
		if !slices.Contains(c.Auth.Offered, tool) && c.Reach.Status(tool) != toolreach.Callable {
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

func runWorkerMessageBodyLimitMatrix(
	ctx context.Context,
	s *Stock,
	harness *oarproducers.Harness,
	cells []oarproducers.AuthCell,
	sum *CartesianSummary,
) error {
	sendTools, err := hoststate.DeriveMessageSendTools(harness.Rules, s.Schemas)
	if err != nil {
		return err
	}
	for _, toolSpec := range sendTools {
		roleCells := selectWorkerMessageLimitCells(cells, toolSpec.Role, toolSpec.Tool)
		if len(roleCells) == 0 {
			return fmt.Errorf("worker message body limit matrix: no %s cells offer %s", toolSpec.Role, toolSpec.Tool)
		}
		for _, cell := range roleCells {
			canWrite := tools.CanCallTool(cell.Reach, "write")
			for _, band := range hoststate.MessageBodySizeBands() {
				if !band.OverLimit {
					continue
				}
				rej := toolrejection.WorkerMessageTooLarge(toolSpec.Tool, toolSpec.Field, band.Bytes, workerrecords.MaxMessageBodyBytes)
				obs := harness.ObserveRejectedTool(
					ctx,
					cell,
					toolSpec.Tool,
					map[string]any{toolSpec.Field: strings.Repeat("x", band.Bytes)},
					rej,
				)
				lbl := fmt.Sprintf("oar/%s:tool=%s:band=%s:can_write=%t (%s)", policycode.WorkerMessageTooLarge.String(), toolSpec.Tool, band.Band, canWrite, cell.Label)
				if strings.TrimSpace(obs.HostActions) == "" {
					sum.Violations = append(sum.Violations, lbl+": empty rendered refusal")
					continue
				}
				if obs.RejectionField != toolSpec.Field {
					sum.Violations = append(sum.Violations, fmt.Sprintf("%s: observation rejection_field=%q, want %q", lbl, obs.RejectionField, toolSpec.Field))
				}
				viols := checkClaimsOnce(s, lbl, obs.HostActions, cell.Auth, cell.Mode, cell.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, false)
				sum.Violations = append(sum.Violations, viols...)
				sum.CoordinatingReadOnlyViolations = append(sum.CoordinatingReadOnlyViolations, checkCoordinatingReadOnlyCellRender(lbl, obs.HostActions, cell, viols)...)
			}
		}
	}
	return nil
}
