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

	for _, row := range workerMessageRows {
		seenWritable := map[bool]bool{}
		for _, cell := range selectRowCells(cells, row.role, row.operation) {
			seenWritable[tools.CanCallTool(cell.Reach, "write")] = true
		}
		if !seenWritable[true] || !seenWritable[false] {
			t.Fatalf("%s by a %s lacks a reader that can or cannot write files: seen=%v", row.operation, row.role, seenWritable)
		}
	}
}
