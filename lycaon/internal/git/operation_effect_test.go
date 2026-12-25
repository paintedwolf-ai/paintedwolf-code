package git

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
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
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := tc.res.Effect(); got != tc.want {
				t.Fatalf("Effect() = %q, want %q", got, tc.want)
			}
		})
	}
}

// Recording history after an operation completed must not downgrade its effect to none.
func TestOperateReportsCompletedEffectWhenHistoryRecordingFails(t *testing.T) {
	t.Parallel()
	unrecorded := errors.New("history store closed")
	failHistory := func(ctx context.Context) context.Context {
		return gitstate.WithMutationObserver(ctx, func(context.Context, string, []string) (func(context.Context) error, error) {
			return func(context.Context) error { return unrecorded }, nil
		})
	}
	for name, setup := range map[string]func(t *testing.T, dir string) OperationRequest{
		"checkout": func(t *testing.T, dir string) OperationRequest {
			gittest.Run(t, dir, "branch", "topic")
			return OperationRequest{Kind: "checkout", Branch: "topic"}
		},
		"add": func(t *testing.T, dir string) OperationRequest {
			operationWrite(t, dir, "shared.txt", "staged\n")
			return OperationRequest{Kind: "add", Paths: []string{"shared.txt"}}
		},
		"stash save": func(t *testing.T, dir string) OperationRequest {
			operationWrite(t, dir, "shared.txt", "stashed\n")
			return OperationRequest{Kind: "stash", Action: "save", Message: "wip"}
		},
		"merge": func(t *testing.T, dir string) OperationRequest {
			gittest.Run(t, dir, "checkout", "-b", "topic")
			operationWrite(t, dir, "topic.txt", "topic\n")
			gittest.CommitAll(t, dir, "Topic change")
			gittest.Run(t, dir, "checkout", "main")
			return OperationRequest{Kind: "merge", Ref: "topic"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := operationFixture(t)
			req := setup(t, dir)
			res, err := NewManager().Operate(failHistory(t.Context()), dir, req)
			if !errors.Is(err, unrecorded) {
				t.Fatalf("err = %v, want %v", err, unrecorded)
			}
			if got := res.Effect(); got != toolcontract.EffectCompleted {
				t.Fatalf("Effect() = %q, want %q (status=%q attempted=%t observed=%t)", got, toolcontract.EffectCompleted, res.Status, res.Attempted, res.AfterObserved)
			}
		})
	}
}
