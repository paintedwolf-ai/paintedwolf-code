package questionrelations

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

const (
	planRequirement     = "plan"
	planItemRequirement = "plan_item"
	checkRequirement    = "objective"
)

// readPlanRequirements judges the session's plan, the items it waits for and
// their present checks. An item's subject is its plan.id and a check's its plan_checks.id.
func readPlanRequirements(ctx context.Context, rc ReaderContext, sessionID string, kinds []string, id string) ([]recordrelations.RequirementsRow, error) {
	snapshot, err := progress.SnapshotTx(ctx, rc.Tx, sessionID)
	if err != nil {
		return nil, err
	}
	planID := planRequirement + ":" + sessionID
	var out []recordrelations.RequirementsRow
	add := func(row recordrelations.RequirementsRow) {
		if slices.Contains(kinds, row.Kind) && (id == "" || id == row.Id) {
			out = append(out, row)
		}
	}
	var counted []questionledgers.RequirementState
	for _, item := range snapshot.Rows {
		if !item.Counted() {
			continue
		}
		number := strings.TrimPrefix(item.ID, "p")
		itemID := planItemRequirement + ":" + sessionID + ":" + number
		var check *progress.Standing
		if record := item.Verification; record != nil {
			same, err := record.SameContent(ctx, rc.Content)
			if err != nil {
				return nil, err
			}
			standing := record.CheckStanding(same)
			check = &standing
			checkNumber := strconv.FormatUint(record.CheckID, 10)
			add(recordrelations.RequirementsRow{
				Id: progress.CheckRequirementID(sessionID, record.CheckID), Kind: checkRequirement, ParentId: &itemID, Subject: &checkNumber,
				State: string(standing.State), Reason: optString(string(standing.Reason)), SameContent: optBool(same),
			})
		}
		standing := item.ItemStanding(check)
		counted = append(counted, standing.State)
		add(recordrelations.RequirementsRow{
			Id: itemID, Kind: planItemRequirement, ParentId: &planID, Subject: &number,
			State: string(standing.State), Reason: optString(string(standing.Reason)),
		})
	}
	state, reason := questionledgers.AggregateRequirement(counted, string(progress.StandingNoItems))
	add(recordrelations.RequirementsRow{Id: planID, Kind: planRequirement, State: string(state), Reason: optString(reason)})
	return out, nil
}

func shownPlanKinds(shown map[string]bool) []string {
	return slices.DeleteFunc([]string{planRequirement, planItemRequirement, checkRequirement}, func(kind string) bool { return !shown[kind] })
}

// asksForPlan reports whether id can name a row of the plan, whose judgment may
// read files.
func asksForPlan(sessionID, id string) bool {
	return id == "" || id == planRequirement+":"+sessionID ||
		strings.HasPrefix(id, planItemRequirement+":"+sessionID+":") || progress.IsCheckRequirement(sessionID, id)
}
