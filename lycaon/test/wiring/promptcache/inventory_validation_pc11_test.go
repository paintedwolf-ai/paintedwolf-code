package promptcache

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPC11ValidateCombined48CellInventoryFromEnv(t *testing.T) {
	invDir := strings.TrimSpace(os.Getenv("PW_COMBINED_48CELL_INVENTORY_DIR"))
	if invDir == "" {
		return
	}

	paths, err := filepath.Glob(filepath.Join(invDir, "shard*.json"))
	testutil.FailErr(t, "glob shard*.json", err)
	sort.Strings(paths)
	if len(paths) == 0 {
		t.Fatalf("no shard*.json files found in %q", invDir)
	}

	merged, err := MergeAndValidateSharded48CellInventories(
		paths, host48Workloads, host48WindowModeIDs(), host48Routes, true,
	)
	testutil.FailErr(t, "MergeAndValidateSharded48CellInventories(requireAll48Positive=true)", err)

	t.Logf("PC11 Combined 48-Cell Inventory verified: shards=%d total_cells=%d passed_positive=%d expected_pre_pc07_refusals=%d failed=%d",
		len(paths), merged.TotalCells, merged.PassedPositive, merged.ExpectedPrePC07Refusals, merged.Failed)

	if outPath := strings.TrimSpace(os.Getenv("PW_COMBINED_48CELL_INVENTORY_OUT")); outPath != "" {
		testutil.FailErr(t, "mkdir PW_COMBINED_48CELL_INVENTORY_OUT", os.MkdirAll(filepath.Dir(outPath), 0o755))
		encoded, marshalErr := merged.MarshalJSONSummary()
		testutil.FailErr(t, "MarshalJSONSummary", marshalErr)
		testutil.FailErr(t, "write PW_COMBINED_48CELL_INVENTORY_OUT", os.WriteFile(outPath, []byte(encoded+"\n"), 0o600))
	}
}

// TestPC11ValidateCombined48CellInventoryRejectsIncomplete verifies that
// MergeAndValidateSharded48CellInventories(..., requireAll48Positive=true)
// accepts a complete 48-cell positive inventory and rejects a missing cell or
// non-positive outcome.
func TestPC11ValidateCombined48CellInventoryRejectsIncomplete(t *testing.T) {
	windowModes := host48WindowModeIDs()
	allCells := make([]HostWorkloadCellInventory, 0, 48)
	for _, w := range host48Workloads {
		for _, wm := range windowModes {
			for _, r := range host48Routes {
				allCells = append(allCells, HostWorkloadCellInventory{
					CellID:     fmt.Sprintf("%s/%s/%s", w, wm, r),
					Workload:   w,
					WindowMode: wm,
					Route:      r,
					Outcome:    HostCellOutcomePassedPositive,
				})
			}
		}
	}

	writeShards := func(t *testing.T, cells []HostWorkloadCellInventory) []string {
		t.Helper()
		dir := t.TempDir()
		mid := len(cells) / 2
		parts := [][]HostWorkloadCellInventory{cells[:mid], cells[mid:]}
		paths := make([]string, 0, len(parts))
		for i, part := range parts {
			summary := BuildHost48CellInventorySummary(part)
			encoded, err := summary.MarshalJSONSummary()
			testutil.FailErr(t, "marshal shard", err)
			p := filepath.Join(dir, fmt.Sprintf("shard%d.json", i+1))
			testutil.FailErr(t, "write shard", os.WriteFile(p, []byte(encoded+"\n"), 0o600))
			paths = append(paths, p)
		}
		return paths
	}

	// Positive control: all 48 cells passed_positive across 2 shards.
	completePaths := writeShards(t, allCells)
	merged, err := MergeAndValidateSharded48CellInventories(completePaths, host48Workloads, windowModes, host48Routes, true)
	testutil.FailErr(t, "complete 48-cell positive inventory", err)
	if merged.TotalCells != 48 || merged.PassedPositive != 48 || merged.ExpectedPrePC07Refusals != 0 || merged.Failed != 0 {
		t.Fatalf("unexpected merged counts: %+v", merged)
	}

	t.Run("missing_cell", func(t *testing.T) {
		incomplete := append([]HostWorkloadCellInventory(nil), allCells[:47]...)
		paths := writeShards(t, incomplete)
		if _, err := MergeAndValidateSharded48CellInventories(paths, host48Workloads, windowModes, host48Routes, true); err == nil {
			t.Fatal("expected error when 1 of 48 cells is missing")
		}
	})

	t.Run("non_positive_outcome", func(t *testing.T) {
		nonPositive := append([]HostWorkloadCellInventory(nil), allCells...)
		nonPositive[0].Outcome = HostCellOutcomeExpectedPrePC07Refusal
		paths := writeShards(t, nonPositive)
		if _, err := MergeAndValidateSharded48CellInventories(paths, host48Workloads, windowModes, host48Routes, true); err == nil {
			t.Fatal("expected error when requireAll48Positive=true and a cell has expected_pre_pc07_refusal")
		}
	})
}

// TestPC11DeclaredCompactionTriggerPolicy verifies the independent declared
// compaction trigger boundaries (below/at percentage threshold, at/above hard
// ceiling, at/above row bound), the distinction between background scheduling
// and justified adoption, and rejection of premature or extra history cuts.
