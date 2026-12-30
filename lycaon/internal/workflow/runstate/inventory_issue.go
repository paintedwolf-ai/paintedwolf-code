package runstate

import (
	"github.com/lycaon/lycaon/internal/guidance"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
)

// InventoryIssue is a verdict's scanner-inventory shortfall with the facts a
// corrected resubmission needs.
type InventoryIssue struct {
	guidance.ReportDocumentIssue
	// Unaccounted are the settled groups no claim links and no set-aside selects.
	Unaccounted []scanfindings.InventoryGroup
	// Regressed are groups this phase's previous submission had accounted for.
	Regressed []string
}

// Bounds on the refusal's structured facts: ids stay complete for any inventory
// a review can hold; full rows carry locations for the first groups.
const (
	inventoryIDLimit  = 64
	inventoryRowLimit = 24
)

// Details are the refusal facts beside the bounded offender sample.
func (i *InventoryIssue) Details() map[string]any {
	details := guidance.OffenderHintData(i.Offenders)
	details["reason"] = i.Reason
	details["offender_count"] = i.Count
	details["offenders_omitted"] = max(0, i.Count-len(i.Offenders))
	ids := make([]string, 0, min(len(i.Unaccounted), inventoryIDLimit))
	rows := make([]map[string]any, 0, min(len(i.Unaccounted), inventoryRowLimit))
	for n, g := range i.Unaccounted {
		if n < inventoryIDLimit {
			ids = append(ids, g.ID)
		}
		if n < inventoryRowLimit {
			rows = append(rows, map[string]any{
				"id": g.ID, "scanner": g.Scanner, "level": string(g.Level), "rule_id": g.RuleID,
				"paths": append([]string(nil), g.Paths...),
			})
		}
	}
	details["unaccounted_group_ids"] = ids
	details["unaccounted_omitted"] = max(0, len(i.Unaccounted)-inventoryIDLimit)
	details["unaccounted_groups"] = rows
	details["unaccounted_groups_omitted"] = max(0, len(i.Unaccounted)-inventoryRowLimit)
	details["regressed_group_ids"] = append([]string(nil), i.Regressed...)
	return details
}
