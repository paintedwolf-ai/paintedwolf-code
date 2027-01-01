package runstate

import (
	"strings"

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

// inventoryExamples bounds the groups a refusal names. How many there are is
// stated beside them, and a set-aside selects groups by scanner and paths.
const inventoryExamples = 5

// Details are the refusal facts beside the bounded offender sample.
func (i *InventoryIssue) Details() map[string]any {
	details := guidance.OffenderHintData(i.Offenders)
	details["reason"] = i.Reason
	details["offender_count"] = i.Count
	details["offenders_omitted"] = max(0, i.Count-len(i.Offenders))
	examples := make([]string, 0, inventoryExamples)
	for _, g := range i.Unaccounted[:min(len(i.Unaccounted), inventoryExamples)] {
		facts := []string{g.Scanner, g.RuleID}
		if len(g.Paths) > 0 {
			facts = append(facts, g.Paths[0])
		}
		examples = append(examples, g.ID+" ("+strings.Join(facts, ", ")+")")
	}
	details["unaccounted_examples"] = examples
	details["unaccounted_omitted"] = len(i.Unaccounted) - len(examples)
	regressed := i.Regressed[:min(len(i.Regressed), inventoryExamples)]
	details["regressed_group_ids"] = append([]string(nil), regressed...)
	details["regressed_omitted"] = len(i.Regressed) - len(regressed)
	return details
}
