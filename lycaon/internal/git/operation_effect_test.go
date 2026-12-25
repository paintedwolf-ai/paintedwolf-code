package git

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestOperationResultEffect(t *testing.T) {
	t.Parallel()
	before := RepositoryState{Branch: "main", Head: "aaa", Index: "idx1"}
	changed := RepositoryState{Branch: "topic", Head: "bbb", Index: "idx2"}

	cases := map[string]struct {
		res  OperationResult
		want toolcontract.EffectCertainty
	}{
		"not attempted": {
			res:  OperationResult{Attempted: false, Status: OperationFailed},
			want: toolcontract.EffectNone,
		},
		"completed": {
			res:  OperationResult{Attempted: true, Status: OperationCompleted, Before: before, After: changed, AfterObserved: true},
			want: toolcontract.EffectCompleted,
		},
		"conflicts": {
			res:  OperationResult{Attempted: true, Status: OperationConflicts, Before: before, After: changed, AfterObserved: true},
			want: toolcontract.EffectCompleted,
		},
		"no-op": {
			res:  OperationResult{Attempted: true, Status: OperationNoOp, Before: before, After: before, AfterObserved: true},
			want: toolcontract.EffectNone,
		},
		"failed after a change": {
			res:  OperationResult{Attempted: true, Status: OperationFailed, Before: before, After: changed, AfterObserved: true},
			want: toolcontract.EffectCompleted,
		},
		"failed without a change": {
			res:  OperationResult{Attempted: true, Status: OperationFailed, Before: before, After: before, AfterObserved: true},
			want: toolcontract.EffectNone,
		},
		"unreadable post-state": {
			res:  OperationResult{Attempted: true, Status: OperationFailed, Before: before, AfterObserved: false},
			want: toolcontract.EffectUnknown,
		},
		"unreadable post-state after stash applied": {
			res:  OperationResult{Attempted: true, Status: OperationFailed, Before: before, AfterObserved: false, Stash: StashResult{Step: StashApplied}},
			want: toolcontract.EffectCompleted,
		},
		"failed with stash still listed": {
			res:  OperationResult{Attempted: true, Status: OperationFailed, Before: before, After: before, AfterObserved: true, Stash: StashResult{Step: StashStillListed}},
			want: toolcontract.EffectUnknown,
		},
		"failed with stash put back": {
			res:  OperationResult{Attempted: true, Status: OperationFailed, Before: before, After: before, AfterObserved: true, Stash: StashResult{Step: StashUntouched, PutBack: "deadbeef"}},
			want: toolcontract.EffectCompleted,
		},
		"undeclared status": {
			res:  OperationResult{Attempted: true, Status: OperationStatus("undeclared"), Before: before, After: before, AfterObserved: true},
			want: toolcontract.EffectUnknown,
		},
		"empty status with unreadable post-state after stash applied": {
			res:  OperationResult{Attempted: true, Before: before, AfterObserved: false, Stash: StashResult{Step: StashApplied}},
			want: toolcontract.EffectCompleted,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := tc.res.Effect(); got != tc.want {
				t.Fatalf("Effect() = %q, want %q", got, tc.want)
			}
		})
	}
}
