package runstate

import (
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"testing"
)

func TestInventoryIssueDetailsCarryEveryIdAndTheDroppedOnes(t *testing.T) {
	groups := make([]scanfindings.InventoryGroup, 0, inventoryIDLimit+3)
	for i := range inventoryIDLimit + 3 {
		groups = append(groups, scanfindings.InventoryGroup{ID: "group:" + string(rune('a'+i%26)) + string(rune('0'+i/26)), Scanner: "secrets", RuleID: "token", Paths: []string{"src/a.go"}})
	}
	issue := &InventoryIssue{
		ReportDocumentIssue: guidance.ReportDocumentIssue{Code: policycode.ReportInventoryUnaccounted, Reason: "r", Count: len(groups)},
		Unaccounted:         groups,
		Regressed:           []string{groups[1].ID},
	}
	details := issue.Details()
	if ids := details["unaccounted_group_ids"].([]string); len(ids) != inventoryIDLimit || ids[0] != groups[0].ID {
		t.Fatalf("ids = %d, want the first %d", len(ids), inventoryIDLimit)
	}
	if details["unaccounted_omitted"] != 3 {
		t.Fatalf("omitted = %v", details["unaccounted_omitted"])
	}
	rows := details["unaccounted_groups"].([]map[string]any)
	if len(rows) != inventoryRowLimit || rows[0]["paths"].([]string)[0] != "src/a.go" {
		t.Fatalf("rows = %+v", rows)
	}
	if regressed := details["regressed_group_ids"].([]string); len(regressed) != 1 || regressed[0] != groups[1].ID {
		t.Fatalf("regressed = %v", regressed)
	}
}

func TestInventoryIssueDetailsBoundaryCounts(t *testing.T) {
	for _, tc := range []struct {
		total       int
		wantRows    int
		wantRowsOm  int
		wantIDs     int
		wantIDsOm   int
	}{
		{24, 24, 0, 24, 0},
		{25, 24, 1, 25, 0},
		{64, 24, 40, 64, 0},
		{65, 24, 41, 64, 1},
	} {
		groups := make([]scanfindings.InventoryGroup, 0, tc.total)
		for i := range tc.total {
			groups = append(groups, scanfindings.InventoryGroup{
				ID:      "group:" + string(rune('a'+i%26)) + string(rune('0'+i/26)),
				Scanner: "secrets",
				RuleID:  "token",
				Paths:   []string{"src/a.go"},
			})
		}
		issue := &InventoryIssue{
			ReportDocumentIssue: guidance.ReportDocumentIssue{Code: policycode.SubmitVerdictInventoryUnaccounted, Reason: "r", Count: tc.total},
			Unaccounted:         groups,
		}
		details := issue.Details()
		if got := len(details["unaccounted_groups"].([]map[string]any)); got != tc.wantRows {
			t.Fatalf("total=%d: rows=%d want=%d", tc.total, got, tc.wantRows)
		}
		if got := details["unaccounted_groups_omitted"]; got != tc.wantRowsOm {
			t.Fatalf("total=%d: unaccounted_groups_omitted=%v want=%d", tc.total, got, tc.wantRowsOm)
		}
		if got := len(details["unaccounted_group_ids"].([]string)); got != tc.wantIDs {
			t.Fatalf("total=%d: ids=%d want=%d", tc.total, got, tc.wantIDs)
		}
		if got := details["unaccounted_omitted"]; got != tc.wantIDsOm {
			t.Fatalf("total=%d: unaccounted_omitted=%v want=%d", tc.total, got, tc.wantIDsOm)
		}
	}
}
