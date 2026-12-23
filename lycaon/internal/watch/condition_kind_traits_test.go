package watch

import (
	"errors"
	"slices"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/watchkind"
)

// Every declared kind follows its declared traits at each consumer: root-bound
// kinds need a bound root grant, and only standing kinds may be drafted or kept.
func TestConditionKindTraitsGovernEveryConsumer(t *testing.T) {
	allKinds := watchkind.Matching(func(watchkind.Kind) bool { return true })
	everyKind := map[string]map[string]bool{"coordinator": {}}
	for _, kind := range allKinds {
		everyKind["coordinator"][kind] = true
	}
	rootless := allowedConditionsForCall(everyKind, "coordinator", true)
	rooted := allowedConditionsForCall(everyKind, "coordinator", false)

	for _, kind := range allKinds {
		traits, ok := watchkind.Lookup(kind)
		if !ok {
			t.Fatalf("watchkind.Lookup(%q) = false", kind)
		}
		t.Run(kind, func(t *testing.T) {
			cond := awaitstore.Condition{Kind: kind, Root: "unbound"}

			if rootless[kind] == traits.SourceBacked || !rooted[kind] {
				t.Fatalf("rootless allow=%v rooted allow=%v for rootBound=%v", rootless[kind], rooted[kind], traits.SourceBacked)
			}
			if covered := (Authority{}).Covers(Authority{}, []awaitstore.Condition{cond}, &cond); covered == traits.SourceBacked {
				t.Fatalf("Covers without a root grant = %v for rootBound=%v", covered, traits.SourceBacked)
			}
			bindErr := bindAgentSources(&RegisterRequest{Conditions: []awaitstore.Condition{cond}})
			if (bindErr != nil) != traits.SourceBacked {
				t.Fatalf("bindAgentSources without a root grant err=%v for rootBound=%v", bindErr, traits.SourceBacked)
			}
			if got := hasStandingSourceCondition([]awaitstore.Condition{cond}); got != traits.SourceBacked {
				t.Fatalf("hasStandingSourceCondition = %v for rootBound=%v", got, traits.SourceBacked)
			}

			reg := Registration{Owner: Owner{Kind: OwnerSession}, Lifecycle: Lifecycle{State: StateLive}, Conditions: []awaitstore.Condition{cond}}
			if got := IsAgentWatchKeepable(reg); got != traits.Standing {
				t.Fatalf("IsAgentWatchKeepable = %v for standing=%v", got, traits.Standing)
			}
			_, draftErr := parseStandingDraftArg(map[string]any{"name": "Review", "prompt": "Check"}, []awaitstore.Condition{cond}, DeliveryCollect, false, false, true, "project", ToolDeps{})
			var verr *ValidationError
			kindRejected := errors.As(draftErr, &verr) && slices.Contains(verr.Fields, "conditions.0.kind")
			if kindRejected == traits.Standing || (traits.Standing && draftErr != nil) {
				t.Fatalf("standing draft kind rejection = %v (err %v) for standing=%v", kindRejected, draftErr, traits.Standing)
			}
		})
	}
}
