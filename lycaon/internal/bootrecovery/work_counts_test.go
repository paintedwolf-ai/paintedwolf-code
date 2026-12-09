package bootrecovery

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Each entry that runs counts once, failed or not; an entry blocked by a failed
// dependency does not run and does not count.
func TestRunCountsStartupTasksThatRan(t *testing.T) {
	r := New()
	testutil.FailErr(t, "register settled", r.Register(journal("work-count-settled", nil, ok)))
	testutil.FailErr(t, "register failing", r.Register(journal("work-count-failing", nil, func(context.Context) error {
		return errors.New("diverged")
	})))
	testutil.FailErr(t, "register blocked", r.Register(journal("work-count-blocked", []string{"work-count-failing"}, ok)))
	before := map[string]int64{}
	for _, name := range []string{"work-count-settled", "work-count-failing", "work-count-blocked"} {
		before[name] = startupTasks.Count(name)
	}
	_, err := r.Run(context.Background(), PhaseBuild)
	testutil.FailErr(t, "run build phase", err)
	want := map[string]int64{"work-count-settled": 1, "work-count-failing": 1, "work-count-blocked": 0}
	for name, runs := range want {
		if got := startupTasks.Count(name) - before[name]; got != runs {
			t.Fatalf("%s counted %d runs, want %d", name, got, runs)
		}
	}
}
