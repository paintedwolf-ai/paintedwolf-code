package workerlane

import "testing"

func TestSelectFollowsTheWorkspaceTable(t *testing.T) {
	for _, tc := range []struct {
		name  string
		facts Facts
		want  Selection
	}{
		{"read round", Facts{}, Selection{Action: ActionSource}},
		{"first write round", Facts{Write: true}, Selection{Action: ActionPrepare}},
		{"stacked first round", Facts{Write: true, BuildFrom: "cp-base"}, Selection{Action: ActionPrepare, FromCheckpoint: "cp-base"}},
		{"corrections keep the lane", Facts{Write: true, HasLane: true}, Selection{Action: ActionKeep}},
		{"landed refreshes", Facts{Write: true, HasLane: true, LaneLanded: true}, Selection{Action: ActionRefresh}},
		{"lost lane starts again on what it held", Facts{Write: true, HasLane: true, LaneLost: true, BuildFrom: "cp-1"}, Selection{Action: ActionPrepare, FromCheckpoint: "cp-1"}},
		{"rejected work resets to the clean point", Facts{Write: true, HasLane: true, LaneRefused: true, BuildFrom: "cp-1"}, Selection{Action: ActionReset, FromCheckpoint: "cp-1"}},
		{"rejected work with nothing clean below resets to source", Facts{Write: true, HasLane: true, LaneRefused: true, LaneLost: true}, Selection{Action: ActionReset}},
		{"reviewer gets its subject", Facts{Write: true, HasLane: true, Reviewer: true, SubjectCheckpoint: "cp-r"}, Selection{Action: ActionSubject, FromCheckpoint: "cp-r"}},
		{"recovery holds", Facts{Write: true, HasLane: true, RecoveryRequired: true, LaneLanded: true}, Selection{Action: ActionHold, Hold: HoldRecovery}},
		{"live holders hold", Facts{Write: true, HasLane: true, HoldersUnresolved: true}, Selection{Action: ActionHold, Hold: HoldUnresolvedHolders}},
		{"pending landing holds", Facts{Write: true, HasLane: true, PromotionUnsettled: true}, Selection{Action: ActionHold, Hold: HoldPromotion}},
		{"holds apply to reviewers too", Facts{Reviewer: true, RecoveryRequired: true}, Selection{Action: ActionHold, Hold: HoldRecovery}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Select(tc.facts); got != tc.want {
				t.Fatalf("Select(%+v) = %+v, want %+v", tc.facts, got, tc.want)
			}
		})
	}
}
