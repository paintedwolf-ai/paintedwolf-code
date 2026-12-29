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
		if counts.Known || counts.Stored != nil {
			t.Fatalf("ViewScan(nil FindingsStored) = %+v, want Known=false Stored=nil", counts)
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
	})

	t.Run("explicit_zero_findings_stored_is_known_zero", func(t *testing.T) {
		scan := api.CodeScan{
			ID:             "scan-zero",
			Status:         api.CodeScanStatusComplete,
			FindingSetID:   "fs-0",
			FindingsStored: new(0),
		}
		if total, ok := storedFindingTotal(scan); !ok || total != 0 {
			t.Fatalf("storedFindingTotal(*0) = (%d, %v), want (0, true)", total, ok)
		}
		_, counts := (InventoryScope{}).ViewScan(scan)
		if !counts.Known || counts.Stored == nil || *counts.Stored != 0 {
			t.Fatalf("ViewScan(*0 FindingsStored) = %+v, want Known=true Stored=*0", counts)
		}
	})
}
