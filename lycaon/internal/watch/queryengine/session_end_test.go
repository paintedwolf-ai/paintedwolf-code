package queryengine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
)

func (f *fireFixture) watches() *watch.Store {
	return watch.NewStore(f.sessions.DB(), nil, func(context.Context, watch.Registration) (bool, watch.AuthorityReason, error) {
		return true, "", nil
	})
}

func (f *fireFixture) register(id string) error {
	_, refusal, err := f.engine.Register(context.Background(), RegisterInput{
		WatchID: id, Handle: "w_" + id, Route: f.route, Repeat: true,
		Request: sqlshape.AnalyzeRequest{Database: "$db/records.db", SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeSatisfied},
	})
	if refusal != nil {
		return fmt.Errorf("refused: %+v", refusal)
	}
	return err
}

// next takes the next fire and shows it in a stored message.
func (f *fireFixture) next(t *testing.T) (DeliveryEnvelope, bool) {
	t.Helper()
	fire, ok, err := f.arbiter.Reserve(t.Context(), "w_watch", f.route)
	testutil.FailErr(t, "reserve", err)
	if !ok {
		return DeliveryEnvelope{}, false
	}
	defer fire.Release()
	_, err = f.sessions.DB().ExecContext(t.Context(), `UPDATE watch_query_deliveries SET shown_at='now', shown_ref='m' WHERE presentation_id=?`, fire.ID)
	testutil.FailErr(t, "show the fire", err)
	return fire.Envelope, true
}

func (f *fireFixture) count(t *testing.T, table, where string) (n int) {
	t.Helper()
	testutil.FailErr(t, "count "+table, f.sessions.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM "+table+" WHERE "+where).Scan(&n))
	return n
}

// After a person stops a session, its subscriptions are over for good: also
// when the host dies at once, and also after the person writes again. What the
// session was owed stays owed, and it learns that the subscription ended.
func TestAStoppedSessionKeepsNoSubscription(t *testing.T) {
	for _, paused := range []bool{false, true} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("paused=%t/restart=%t", paused, restart), func(t *testing.T) {
				f := newFireFixture(t)
				f.down = true
				f.fire(t, "before", true)
				f.down = false
				if paused {
					testutil.FailErr(t, "pause", f.engine.PauseForRoute(t.Context(), f.route, "w_watch"))
				}
				watches := f.watches()
				sessions := []string{f.route.SessionID}
				testutil.FailErr(t, "stop", watches.FenceSessions(t.Context(), sessions, f.engine.EndStoppedSessionsTx))
				if restart {
					f.start(t)
				} else {
					testutil.FailErr(t, "follow the stop", f.engine.SessionsStopped(t.Context(), sessions))
				}
				if err := f.register("late"); !errors.Is(err, watch.ErrSessionStopped) {
					t.Errorf("a registration in a stopped session = %v", err)
				}
				testutil.FailErr(t, "the person writes again", watches.ClearSessionStopFence(t.Context(), f.route.SessionID))
				f.fire(t, "after", true)

				var got []string
				for {
					env, ok := f.next(t)
					if !ok {
						break
					}
					if env.Reason == DeliveryTerminal {
						got = append(got, string(env.TerminalReason))
						continue
					}
					got = append(got, env.Rows[0].Values[0].Text)
				}
				if want := []string{"before", string(TerminalSessionStopped)}; fmt.Sprint(got) != fmt.Sprint(want) {
					t.Errorf("the session is shown %v, want %v", got, want)
				}
				if n := f.count(t, "watch_query_subscriptions", "state != 'terminal'"); n != 0 {
					t.Errorf("%d subscriptions live after the stop", n)
				}
			})
		}
	}
}

// The stop and the end of the subscriptions are one fact.
func TestAStopThatFailsEndsNothing(t *testing.T) {
	f := newFireFixture(t)
	broken := errors.New("disk full")
	err := f.watches().FenceSessions(t.Context(), []string{f.route.SessionID}, f.engine.EndStoppedSessionsTx,
		func(context.Context, *sql.Tx, []string) error { return broken })
	if !errors.Is(err, broken) {
		t.Fatalf("stop = %v", err)
	}
	f.fire(t, "f1", true)
	if _, id := f.reserve(t, "wide"); id != "f1" {
		t.Fatalf("the subscription no longer fires: %q", id)
	}
	testutil.FailErr(t, "register", f.register("other"))
}

// A deleted session takes its subscriptions, their fires and rows with it, and
// neither the running engine nor a restarted one tries them again.
func TestADeletedSessionLeavesNothing(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			f := newFireFixture(t)
			f.down = true
			f.fire(t, "f1", true)
			f.down = false
			if f.count(t, "watch_query_retained_bodies", "1") == 0 {
				t.Fatal("no rows were kept")
			}
			testutil.FailErr(t, "delete", f.sessions.Sessions.Delete(t.Context(), f.route.SessionID))
			if restart {
				f.start(t)
			}
			f.fire(t, "f2", true)
			for _, table := range []string{"watch_query_subscriptions", "watch_query_deliveries", "watch_query_retained_bodies"} {
				if n := f.count(t, table, "1"); n != 0 {
					t.Errorf("%s keeps %d rows", table, n)
				}
			}
			if _, ok := f.engine.Subscription("watch"); ok {
				t.Error("the engine keeps the subscription")
			}
		})
	}
}

// What an evaluation remembers is of no use to a subscription that has ended,
// and it can be large.
func TestAnEndedSubscriptionStoresNoWorkingState(t *testing.T) {
	for _, reason := range []TerminalReason{TerminalCanceled, TerminalExpired, TerminalSQLError, TerminalSessionStopped} {
		t.Run(string(reason), func(t *testing.T) {
			f := newFireFixture(t)
			f.fire(t, "f1", true)
			testutil.FailErr(t, "end", f.engine.store.CancelAtomic(t.Context(), "watch", reason))
			if n := f.count(t, "watch_query_subscriptions", "position_json='[]' AND multiset_json='{}' AND keyed_json='{}' AND pending_occ_json='[]'"); n != 1 {
				t.Error("working state is still stored")
			}
		})
	}
}
