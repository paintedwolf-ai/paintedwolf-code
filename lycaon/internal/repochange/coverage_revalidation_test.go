package repochange_test

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
)

// Complete coverage alone does not vouch for a root without limit: macOS drops
// changes without saying so.
func TestCompleteWatchVouchesWithoutLimitOnlyWhenProven(t *testing.T) {
	read := time.Now()
	for _, tc := range []struct {
		name    string
		control func(string)
		proven  bool
	}{
		{name: "platform stream", control: func(string) {}, proven: repochange.PlatformBarrierOrdered},
		{name: "stream that cannot prove delivery", control: func(root string) {
			repochangetest.ControlStream(t, root, repochange.SettleUnproven)
		}},
		{name: "stream that proves delivery", control: func(root string) {
			repochangetest.ControlStream(t, root, repochange.SettleQuiet)
		}, proven: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tc.control(root)
			repochangetest.Watch(t, root)
			watch := repochange.Coverage(root)
			if !watch.Complete || watch.Proven != tc.proven {
				t.Fatalf("coverage = %+v, want complete and proven=%v", watch, tc.proven)
			}
			for age, due := range map[time.Duration]bool{
				-time.Second: true,
				repochange.CoverageRevalidationInterval - time.Second: false,
				repochange.CoverageRevalidationInterval:               true,
			} {
				if got := watch.RevalidationDue(read, read.Add(age)); got != (due && !tc.proven) {
					t.Errorf("read %v ago: due = %v, want %v", age, got, due && !tc.proven)
				}
			}
			if got := watch.RevalidationDue(time.Time{}, read); got == tc.proven {
				t.Errorf("never read: due = %v, want %v", got, !tc.proven)
			}
		})
	}
}
