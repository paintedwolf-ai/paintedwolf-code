package watch

import (
	"errors"
	"slices"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
)

// Every declared kind follows its declared traits at each consumer: root-bound
// kinds need a bound root grant, and only standing kinds may be drafted or kept.
func TestConditionKindTraitsGovernEveryConsumer(t *testing.T) {
	everyKind := map[string]map[string]bool{"coordinator": {}}
	for kind := range allWatchConditionKinds {
		everyKind["coordinator"][kind] = true
	}
	rootless := allowedConditionsForCall(everyKind, "coordinator", true)
	rooted := allowedConditionsForCall(everyKind, "coordinator", false)

	for kind, traits := range allWatchConditionKinds {
		t.Run(kind, func(t *testing.T) {
			cond := awaitstore.Condition{Kind: kind, Root: "unbound"}

			if rootless[kind] == traits.rootBound || !rooted[kind] {
				t.Fatalf("rootless allow=%v rooted allow=%v for rootBound=%v", rootless[kind], rooted[kind], traits.rootBound)
			}
			if covered := (Authority{}).Covers(Authority{}, []awaitstore.Condition{cond}, &cond); covered == traits.rootBound {
				t.Fatalf("Covers without a root grant = %v for rootBound=%v", covered, traits.rootBound)
			}
			bindErr := bindAgentSources(&RegisterRequest{Conditions: []awaitstore.Condition{cond}})
			if (bindErr != nil) != traits.rootBound {
				t.Fatalf("bindAgentSources without a root grant err=%v for rootBound=%v", bindErr, traits.rootBound)
			}
			if got := hasStandingSourceCondition([]awaitstore.Condition{cond}); got != traits.rootBound {
				t.Fatalf("hasStandingSourceCondition = %v for rootBound=%v", got, traits.rootBound)
			}

			reg := Registration{Owner: Owner{Kind: OwnerSession}, Lifecycle: Lifecycle{State: StateLive}, Conditions: []awaitstore.Condition{cond}}
			if got := IsAgentWatchKeepable(reg); got != traits.standing {
				t.Fatalf("IsAgentWatchKeepable = %v for standing=%v", got, traits.standing)
			}
			_, draftErr := parseStandingDraftArg(map[string]any{"name": "Review", "prompt": "Check"}, []awaitstore.Condition{cond}, DeliveryCollect, false, false, true, "project", ToolDeps{})
			var verr *ValidationError
			kindRejected := errors.As(draftErr, &verr) && slices.Contains(verr.Fields, "conditions.0.kind")
			if kindRejected == traits.standing || (traits.standing && draftErr != nil) {
				t.Fatalf("standing draft kind rejection = %v (err %v) for standing=%v", kindRejected, draftErr, traits.standing)
			}
		})
	}
}
