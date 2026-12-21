package promptrender

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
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
		canWrite := cellCanWrite(c)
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

func cellCanWrite(c oarproducers.AuthCell) bool {
	if c.Reach.Status("write") == toolreach.Callable {
		return true
	}
	if forms, ok := toolcontract.RetiredCommandForms("write"); ok && len(forms) > 0 {
		return c.Reach.Program(forms[0])
	}
	return c.Reach.Program("write")
}

func runWorkerMessageBodyLimitMatrix(
	ctx context.Context,
	s *Stock,
	harness *oarproducers.Harness,
	cells []oarproducers.AuthCell,
	sum *CartesianSummary,
) error {
	for _, toolSpec := range hoststate.MessageSendTools() {
		roleCells := selectWorkerMessageLimitCells(cells, toolSpec.Role, toolSpec.Tool)
		if len(roleCells) == 0 {
			return fmt.Errorf("worker message body limit matrix: no %s cells offer %s", toolSpec.Role, toolSpec.Tool)
		}
		for _, cell := range roleCells {
			canWrite := cellCanWrite(cell)
			for _, band := range hoststate.MessageBodySizeBands() {
				if !band.OverLimit {
					continue
				}
				data := map[string]any{
					"tool":            toolSpec.Tool,
					"rejection_field": toolSpec.Field,
					"bytes":           band.Bytes,
					"cap":             workerrecords.MaxMessageBodyBytes,
				}
				obs := harness.ObserveRejectedTool(
					ctx,
					cell,
					toolSpec.Tool,
					map[string]any{toolSpec.Field: strings.Repeat("x", band.Bytes)},
					&toolrejection.ToolReject{Code: "WORKER_MESSAGE_TOO_LARGE", Data: data},
				)
				lbl := fmt.Sprintf("oar/WORKER_MESSAGE_TOO_LARGE:tool=%s:band=%s:can_write=%t (%s)", toolSpec.Tool, band.Band, canWrite, cell.Label)
				if strings.TrimSpace(obs.HostActions) == "" {
					sum.Violations = append(sum.Violations, lbl+": empty rendered refusal")
					continue
				}
				viols := checkClaimsOnce(s, lbl, obs.HostActions, cell.Auth, cell.Mode, cell.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, false)
				sum.Violations = append(sum.Violations, viols...)
				sum.CoordinatingReadOnlyViolations = append(sum.CoordinatingReadOnlyViolations, checkCoordinatingReadOnlyCellRender(lbl, obs.HostActions, cell, viols)...)
				if !strings.Contains(obs.HostActions, toolSpec.Field) {
					sum.Violations = append(sum.Violations, fmt.Sprintf("%s: rendered refusal does not name argument %q", lbl, toolSpec.Field))
				}
				offersFile := strings.Contains(obs.HostActions, "file or artifact reference")
				if canWrite && !offersFile {
					sum.Violations = append(sum.Violations, lbl+": writable recipient was not offered file or artifact route")
				}
				if !canWrite && offersFile {
					sum.Violations = append(sum.Violations, lbl+": read-only recipient was offered file or artifact route")
				}
			}
		}
	}
	return nil
}
