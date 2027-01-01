package coordinatorcontrol

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/guidancedelivery"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A wait may read a fire before a turn opens. Nothing is left to tell then.
func TestAFireThatWasReadIsNotTold(t *testing.T) {
	for unread, tells := range map[int]bool{0: false, 2: true} {
		owed := &Owed{Unread: func(context.Context, string, string) (int, error) { return unread, nil }}
		row := owedresults.Row{Handle: "w_1"}
		notice, err := owed.presentWatchFires(t.Context(), "session", guidancedelivery.OwedEntry{Row: row})
		testutil.FailErr(t, "present the owed fire", err)
		if (notice.Anchor == anchor.WatchFired) != tells {
			t.Errorf("%d unread: notice %+v", unread, notice)
		}
	}
}
