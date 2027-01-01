package workspace

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A held branch reports each place where its recovery stops once, and neither a
// program that is left nor the end of the engine uses a report up.
func TestAHeldBranchReportsEachPlaceWhereItsRecoveryStops(t *testing.T) {
	root := filepath.Join(t.TempDir(), "branch")
	var stop heldStop
	var failure error
	holdUnrecovered([]JobTree{{JobID: "job", Root: root}}, []recovery.WorkerRuntimeReport{{WorkerID: "job"}},
		func(context.Context, string) (heldStop, error) { return stop, failure })
	t.Cleanup(func() { heldBranches.Delete(root) })
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	unreadable, blocked := errors.New("unreadable"), errors.New("blocked")
	for _, round := range []struct {
		name    string
		ctx     context.Context
		stop    heldStop
		failure error
		reports bool
	}{
		{"the engine ends", ended, heldStop{step: heldAtCheck}, context.Canceled, false},
		{"the first step fails", t.Context(), heldStop{step: heldAtCheck}, unreadable, true},
		{"it fails again", t.Context(), heldStop{step: heldAtCheck}, errors.New("unreadable at another time"), false},
		{"a program is left", t.Context(), heldStop{step: heldAtPrograms}, ErrBranchInUse, false},
		{"a later step fails", t.Context(), heldStop{step: heldAtRuntime, reason: "one"}, blocked, true},
		{"it fails again", t.Context(), heldStop{step: heldAtRuntime, reason: "one"}, blocked, false},
		{"it fails for another reason", t.Context(), heldStop{step: heldAtRuntime, reason: "two"}, blocked, true},
	} {
		stop, failure = round.stop, round.failure
		if err := RecoverHeldBranches(round.ctx); errors.Is(err, round.failure) != round.reports || (err != nil) != round.reports {
			t.Errorf("%s: reported %v", round.name, err)
		}
		if !BranchHeld(root) {
			t.Fatalf("%s: the branch is no longer held", round.name)
		}
	}
	failure = nil
	testutil.FailErr(t, "recover the branch", RecoverHeldBranches(t.Context()))
	if BranchHeld(root) {
		t.Error("a recovered branch is still held")
	}
}
