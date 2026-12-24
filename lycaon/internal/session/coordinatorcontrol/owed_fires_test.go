package coordinatorcontrol

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/guidancedelivery"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A wait may read a fire before its turn starts. Nothing is left to tell then.
func TestAFireThatWasReadStartsNoTurnAndIsNotTold(t *testing.T) {
	for unread, tells := range map[int]bool{0: false, 2: true} {
		owed := &Owed{Unread: func(context.Context, string, string) (int, error) { return unread, nil }}
		row := owedresults.Row{Handle: "w_1", StartsTurn: true}
		stands, err := owed.watchStands(t.Context(), "session", row)
		testutil.FailErr(t, "read the owed fire", err)
		notice, err := owed.presentWatchFires(t.Context(), "session", guidancedelivery.OwedEntry{Row: row})
		testutil.FailErr(t, "present the owed fire", err)
		if stands.StartsTurn != tells || (notice.Anchor == anchor.WatchFired) != tells {
			t.Errorf("%d unread: starts a turn = %t, notice %+v", unread, stands.StartsTurn, notice)
		}
	}
}
