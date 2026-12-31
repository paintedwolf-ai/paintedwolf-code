package findings

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestStoredFindingTotalDistinguishesNilUnknownFromZero(t *testing.T) {
	t.Run("finding_set_id_with_nil_findings_stored_is_unknown", func(t *testing.T) {
		scan := api.CodeScan{
			ID:           "scan-unknown",
			Status:       api.CodeScanStatusComplete,
			FindingSetID: "fs-1",
		}
		if total, ok := storedFindingTotal(scan); ok || total != 0 {
			t.Fatalf("storedFindingTotal(nil) = (%d, %v), want (0, false)", total, ok)
		}
		_, counts := (InventoryScope{}).ViewScan(scan)
		if counts.Known || counts.Stored != nil || !counts.Unchecked {
			t.Fatalf("ViewScan(nil FindingsStored) = %+v, want Known=false Stored=nil Unchecked=true", counts)
		}
	})

	t.Run("complete_scan_with_nil_findings_stored_and_zero_count_is_unknown", func(t *testing.T) {
		scan := api.CodeScan{
			ID:     "scan-complete-nil",
			Status: api.CodeScanStatusComplete,
		}
		if total, ok := storedFindingTotal(scan); ok || total != 0 {
			t.Fatalf("storedFindingTotal(complete nil) = (%d, %v), want (0, false)", total, ok)
		}
		_, counts := (InventoryScope{}).ViewScan(scan)
		if counts.Known || counts.Stored != nil || !counts.Unchecked {
			t.Fatalf("ViewScan(complete nil) = %+v, want Known=false Stored=nil Unchecked=true", counts)
		}
	})

	t.Run("pending_scan_without_finding_set_is_not_unchecked", func(t *testing.T) {
		scan := api.CodeScan{
			ID:     "scan-pending",
			Status: api.CodeScanStatusPending,
		}
		_, counts := (InventoryScope{}).ViewScan(scan)
		if counts.Known || counts.Stored != nil || counts.Unchecked {
			t.Fatalf("ViewScan(pending) = %+v, want Known=false Stored=nil Unchecked=false", counts)
		}
	})

	t.Run("complete_pruned_scan_with_nil_findings_stored_and_positive_raw_count_is_unknown", func(t *testing.T) {
		scan := api.CodeScan{
			ID:                "scan-raw-only",
			Status:            api.CodeScanStatusComplete,
			DetailPrunedAt:    "2026-04-01T00:00:00Z",
			ScanFindingCounts: api.ScanFindingCounts{FindingsCount: 5},
		}
		if total, ok := storedFindingTotal(scan); ok || total != 0 {
			t.Fatalf("storedFindingTotal(raw only) = (%d, %v), want (0, false)", total, ok)
		}
		_, counts := (InventoryScope{}).ViewScan(scan)
		if counts.Known || counts.Stored != nil || !counts.Unchecked {
			t.Fatalf("ViewScan(raw only) = %+v, want Known=false Stored=nil Unchecked=true", counts)
		}
	})

	t.Run("explicit_zero_findings_stored_is_known_zero", func(t *testing.T) {
		scan := api.CodeScan{
			ID:                "scan-zero",
			Status:            api.CodeScanStatusComplete,
			FindingSetID:      "fs-0",
			ScanFindingCounts: api.ScanFindingCounts{FindingsStored: new(0)},
		}
		if total, ok := storedFindingTotal(scan); !ok || total != 0 {
			t.Fatalf("storedFindingTotal(*0) = (%d, %v), want (0, true)", total, ok)
		}
		_, counts := (InventoryScope{}).ViewScan(scan)
		if !counts.Known || counts.Stored == nil || *counts.Stored != 0 || counts.Unchecked {
			t.Fatalf("ViewScan(*0 FindingsStored) = %+v, want Known=true Stored=*0 Unchecked=false", counts)
		}
	})
}
