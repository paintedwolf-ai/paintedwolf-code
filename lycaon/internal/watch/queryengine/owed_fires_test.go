package queryengine

import (
	"database/sql"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/testutil"
)

// owed lists the fires the session was not told of, and whether each starts a
// turn.
func (f *fireFixture) owed(t *testing.T) (starts []bool) {
	t.Helper()
	rows, err := owedresults.Open(t.Context(), f.sessions.DB(), f.route.SessionID)
	testutil.FailErr(t, "list owed results", err)
	for _, row := range rows {
		if row.Kind != owedresults.KindWatchFire || row.Handle != "w_watch" {
			t.Fatalf("unexpected owed row %+v", row)
		}
		starts = append(starts, row.StartsTurn)
	}
	return starts
}

func (f *fireFixture) deliverBy(t *testing.T, mode DeliveryMode) {
	t.Helper()
	testutil.FailErr(t, "deliver by "+string(mode), f.engine.SetDeliveryModeForRoute(t.Context(), f.route, "w_watch", mode))
}

// A fire starts a turn when its subscription wakes the session, also when the
// session chose that only after it fired, and never while the person stopped it.
func TestAFireStartsATurnAsItsSubscriptionDelivers(t *testing.T) {
	for _, before := range []DeliveryMode{DeliverCollect, DeliverWake} {
		for _, after := range []DeliveryMode{DeliverCollect, DeliverWake} {
			t.Run(string(before+"/"+after), func(t *testing.T) {
				f := newFireFixture(t)
				f.deliverBy(t, before)
				f.fire(t, "f1", true)
				if got := f.owed(t); len(got) != 1 || got[0] != (before == DeliverWake) {
					t.Fatalf("a fire under %s is owed as %v", before, got)
				}
				f.deliverBy(t, after)
				asked, err := owedresults.SessionsToAsk(t.Context(), f.sessions.DB())
				testutil.FailErr(t, "sessions to ask", err)
				owes, err := f.arbiter.OwesTurn(t.Context(), f.route.SessionID)
				testutil.FailErr(t, "read the owed turn", err)
				if wakes := after == DeliverWake; (len(asked) == 1) != wakes || owes != wakes {
					t.Fatalf("after a change to %s the sessions to ask are %v, owes a turn = %t", after, asked, owes)
				}
				testutil.FailErr(t, "stop session", f.watches().FenceSessions(t.Context(), []string{f.route.SessionID}))
				if asked, err = owedresults.SessionsToAsk(t.Context(), f.sessions.DB()); err != nil || len(asked) != 0 {
					t.Fatalf("a stopped session is asked: %v, %v", asked, err)
				}
			})
		}
	}
}

// Telling of a fire starts no second turn and leaves its rows to be read.
// Reading it first leaves nothing to tell, also across a restart.
func TestAFireIsToldAndReadOnce(t *testing.T) {
	for _, toldFirst := range []bool{true, false} {
		name := "read first"
		if toldFirst {
			name = "told first"
		}
		t.Run(name, func(t *testing.T) {
			f := newFireFixture(t)
			f.fire(t, "f1", true)
			if toldFirst {
				rows, err := owedresults.Open(t.Context(), f.sessions.DB(), f.route.SessionID)
				testutil.FailErr(t, "list owed results", err)
				testutil.FailErr(t, "tell", db.InTx(t.Context(), f.sessions.DB(), db.New(f.sessions.DB()), nil, func(_ *db.Queries, tx *sql.Tx) error {
					_, err := owedresults.CloseTx(t.Context(), tx, f.route.SessionID, owedresults.ClosedByOpening, "notice", []owedresults.Occurrence{rows[0].Occurrence})
					return err
				}))
				f.start(t)
				if got := f.owed(t); len(got) != 0 {
					t.Fatalf("a told fire is owed again: %v", got)
				}
			}
			if waiting, err := f.arbiter.Waiting(t.Context(), f.route.SessionID, "w_watch"); err != nil || waiting != 1 {
				t.Fatalf("%d results wait, %v", waiting, err)
			}
			fire, id := f.reserve(t, "wide")
			if id != "f1" {
				t.Fatalf("reserved %q", id)
			}
			if waiting, err := f.arbiter.Waiting(t.Context(), f.route.SessionID, "w_watch"); err != nil || waiting != 0 {
				t.Fatalf("%d results wait while a wait holds the only one, %v", waiting, err)
			}
			f.storeResult(t, fire.ID)
			fire.Release()
			f.start(t)
			if got := f.owed(t); len(got) != 0 {
				t.Fatalf("a read fire is owed: %v", got)
			}
		})
	}
}

// The end of a wait that showed nothing asks for the fire's turn again.
func TestAReleasedFireIsAskedForAgain(t *testing.T) {
	f := newFireFixture(t)
	f.fire(t, "f1", true)
	var asked []string
	f.arbiter.OnRelease(func(sessionID string) {
		owes, err := f.arbiter.OwesTurn(t.Context(), sessionID)
		testutil.FailErr(t, "read the owed turn", err)
		if owes {
			asked = append(asked, sessionID)
		}
	})
	fire, _ := f.reserve(t, "wide")
	if owes, err := f.arbiter.OwesTurn(t.Context(), f.route.SessionID); err != nil || owes {
		t.Fatalf("a held fire owes a turn: %t, %v", owes, err)
	}
	fire.Release()
	if len(asked) != 1 || asked[0] != f.route.SessionID {
		t.Fatalf("asked %v", asked)
	}
}
