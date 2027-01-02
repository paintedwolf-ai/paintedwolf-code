//go:build integration

package toolhost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// A wide xargs review completes in one call, and its receipt work grows with
// the batches xargs runs, never with the operands in them. The counts are
// deterministic proxies for cost, so the test holds on any runner.
func TestCommandWideReviewCompletesWithoutManualBatching(t *testing.T) {
	for _, count := range []int{100, 13000} {
		f := newPerfFixture(t, nil)
		name := strings.Repeat("a", 60) + ".go"
		if err := os.WriteFile(filepath.Join(f.Dir, name), []byte("hello\n"), 0600); err != nil {
			t.Fatalf("write source: %v", err)
		}
		if err := os.WriteFile(filepath.Join(f.Dir, "args.txt"), []byte(strings.Repeat(name+"\n", count)), 0600); err != nil {
			t.Fatalf("write arguments: %v", err)
		}
		before := f.writerRowChanges(t)
		out, err := f.Call(t, context.Background(), "xargs wc -l < args.txt > counts.txt")
		if err != nil {
			t.Fatalf("wide review: %v", err)
		}
		writes := f.writerRowChanges(t) - before
		var result map[string]any
		if err := json.Unmarshal([]byte(out), &result); err != nil {
			t.Fatalf("decode outcome: %v", err)
		}
		if result["state"] != "completed" {
			t.Fatalf("%d operands: %s", count, out)
		}
		var outcome command.ProgramOutcome
		testutil.FailErr(t, "decode program outcome", json.Unmarshal([]byte(out), &outcome))
		if outcome.Status != 0 {
			t.Fatalf("%d operands status = %d", count, outcome.Status)
		}
		countsRaw, err := os.ReadFile(filepath.Join(f.Dir, "counts.txt"))
		testutil.FailErr(t, "read counts.txt", err)
		operandLines := 0
		for _, line := range strings.Split(strings.TrimSpace(string(countsRaw)), "\n") {
			if strings.HasSuffix(strings.TrimSpace(line), name) {
				operandLines++
			}
		}
		if operandLines != count {
			t.Fatalf("%d operands: wc output recorded %d operand lines, want %d", count, operandLines, count)
		}
		receipts := f.receiptCounts(t, outcome.ProgramID)
		executions := f.Executions(t)
		batches := int64(strings.Count(executions["wc"], "completed;"))
		if batches < 1 || batches > int64(count/5000+1) {
			t.Fatalf("%d operands ran %d wc batches: %v", count, batches, executions)
		}
		// The children are xargs, the write to counts.txt and each wc batch.
		if int64(outcome.ExecutedChildren) != batches+2 {
			t.Fatalf("%d operands: %d children, want xargs, one write and %d wc batches: %v", count, outcome.ExecutedChildren, batches, executions)
		}
		t.Logf("%d operands: batches=%d trace_events=%d row_writes=%d execution_rows=%d executions=%v", count, batches, receipts.traceEvents, writes, receipts.executionRows, executions)
		// Measured: 28 trace events and 51 row writes per program with its one
		// output write, plus 6 and 11 per batch. The bounds leave room for small changes, not per-operand work.
		if receipts.traceEvents > 32+10*batches || writes > 57+18*batches || receipts.executionRows > 2+2*batches {
			t.Fatalf("%d operands: receipt work scaled past %d batches: trace_events=%d row_writes=%d execution_rows=%d",
				count, batches, receipts.traceEvents, writes, receipts.executionRows)
		}
	}
}
