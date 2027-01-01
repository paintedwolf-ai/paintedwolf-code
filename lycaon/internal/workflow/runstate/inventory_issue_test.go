package runstate

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
)

// However many groups are left, the refusal names a few and counts the rest.
func TestInventoryIssueNamesExamplesAndCountsTheRest(t *testing.T) {
	for _, total := range []int{0, 1, inventoryExamples, inventoryExamples + 1, 200} {
		issue := &InventoryIssue{ReportDocumentIssue: guidance.ReportDocumentIssue{Code: policycode.SubmitVerdictInventoryUnaccounted, Count: total}}
		for i := range total {
			id := fmt.Sprintf("group:%d", i)
			issue.Unaccounted = append(issue.Unaccounted, scanfindings.InventoryGroup{ID: id, Scanner: "secrets", RuleID: "token", Paths: []string{"src/a.go"}})
			issue.Regressed = append(issue.Regressed, id)
		}
		details := issue.Details()
		for list, rest := range map[string]string{"unaccounted_examples": "unaccounted_omitted", "regressed_group_ids": "regressed_omitted"} {
			named := len(details[list].([]string))
			if named != min(total, inventoryExamples) || named+details[rest].(int) != total {
				t.Errorf("%d groups: %s names %d and leaves out %v", total, list, named, details[rest])
			}
		}
	}
}
