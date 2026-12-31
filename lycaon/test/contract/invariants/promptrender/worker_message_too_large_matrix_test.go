package promptrender

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

func TestWorkerMessageBodyLimitCartesianMatrix(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	s, err := LoadStock(ctx)
	if err != nil {
		t.Fatalf("LoadStock: %v", err)
	}
	coordStates, err := hoststate.CoordinatorStates(ctx)
	if err != nil {
		t.Fatalf("CoordinatorStates: %v", err)
	}
	workerStates, err := hoststate.WorkerStates(ctx)
	if err != nil {
		t.Fatalf("WorkerStates: %v", err)
	}
	cells, err := buildOARAuthorityCells(ctx, s, coordStates, workerStates)
	if err != nil {
		t.Fatalf("buildOARAuthorityCells: %v", err)
	}
	harness, err := oarproducers.NewHarness(s.Catalog, s.Schemas, s.Engine())
	if err != nil {
		t.Fatalf("NewHarness: %v", err)
	}

	var sum CartesianSummary
	if err := runWorkerMessageBodyLimitMatrix(ctx, s, harness, cells, &sum); err != nil {
		t.Fatalf("runWorkerMessageBodyLimitMatrix: %v", err)
	}
	if len(sum.Violations) > 0 {
		t.Fatalf("promptrender violations:\n%s", strings.Join(sum.Violations, "\n"))
	}
	if len(sum.CoordinatingReadOnlyViolations) > 0 {
		t.Fatalf("coordinating read-only violations:\n%s", strings.Join(sum.CoordinatingReadOnlyViolations, "\n"))
	}

	sendTools, err := hoststate.DeriveMessageSendTools(harness.Rules, s.Schemas)
	if err != nil {
		t.Fatalf("DeriveMessageSendTools: %v", err)
	}
	for _, toolSpec := range sendTools {
		roleCells := selectWorkerMessageLimitCells(cells, toolSpec.Role, toolSpec.Tool)
		seenWritable := map[bool]bool{}
		for _, cell := range roleCells {
			canWrite := tools.CanCallTool(cell.Reach, "write")
			if seenWritable[canWrite] {
				continue
			}
			seenWritable[canWrite] = true
			rej := toolrejection.WorkerMessageTooLarge(toolSpec.Tool, toolSpec.Field, workerrecords.MaxMessageBodyBytes+1, workerrecords.MaxMessageBodyBytes)
			obs := harness.ObserveRejectedTool(
				ctx,
				cell,
				toolSpec.Tool,
				map[string]any{toolSpec.Field: strings.Repeat("x", workerrecords.MaxMessageBodyBytes+1)},
				rej,
			)
			t.Logf("rendered cell tool=%s role=%s field=%s can_write=%t label=%s:\n%s", toolSpec.Tool, toolSpec.Role, obs.RejectionField, canWrite, cell.Label, obs.HostActions)
		}
		if !seenWritable[true] || !seenWritable[false] {
			t.Fatalf("tool=%s role=%s missing write polarity coverage: seen=%v", toolSpec.Tool, toolSpec.Role, seenWritable)
		}
	}
}
