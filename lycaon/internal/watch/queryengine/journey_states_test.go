package queryengine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testutil"
)

func newJourney(t *testing.T, mode sqlshape.Mode) *journey {
	t.Helper()
	j := &journey{
		t: t, database: openQueryEngineTestDB(t), mode: mode, contract: sqlshape.ContractTransactional,
		clock: &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)},
	}
	j.boot()
	return j
}

// What a reader may see can change without a signal, at any moment of a fire. No
// fire of the old view is shown, and nothing that happened is passed over.
func TestAReaderWhoseVisibilityChangesMissesNothing(t *testing.T) {
	for _, mode := range []sqlshape.Mode{sqlshape.ModeSatisfied, sqlshape.ModeChange, sqlshape.ModeOccurrence} {
		for _, moment := range []string{"written", "stored", "offered"} {
			for _, restart := range []bool{false, true} {
				for _, unstorable := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/restart=%t/unstorable=%t", mode, moment, restart, unstorable), func(t *testing.T) {
						j := newJourney(t, mode)
						j.unstorable = unstorable
						j.register()
						j.write()
						if moment != "written" {
							j.refuses = moment == "stored"
							j.engine.StepScheduler(t.Context())
							j.refuses = false
						}
						j.visibility = "-other"
						if restart {
							j.boot()
						}
						j.write()
						j.settle()

						notices := 0
						for _, reason := range j.reasons {
							if reason == DeliveryBasisChanged {
								notices++
							}
							if reason == DeliveryTerminal {
								t.Fatalf("the watch ended: %v", j.reasons)
							}
						}
						switch mode {
						case sqlshape.ModeSatisfied:
							// A condition that was met under the old view has ended its watch.
							ended := moment != "written"
							if len(j.fires) != 1 || (notices == 1) != ended || (len(j.told) == 0) != ended {
								t.Fatalf("fires %v with rows %v", j.reasons, j.told)
							}
							return
						case sqlshape.ModeChange:
							if notices != 1 || len(j.told) != 0 {
								t.Fatalf("fires %v with rows %v, want one notice", j.reasons, j.told)
							}
						case sqlshape.ModeOccurrence:
							if notices != 1 || !slices.Equal(j.told, []int{1, 2}) {
								t.Fatalf("fires %v with rows %v, want one notice and rows 1 and 2", j.reasons, j.told)
							}
						}
						j.told = nil
						j.write()
						j.settle()
						if mode == sqlshape.ModeOccurrence && !slices.Equal(j.told, []int{3}) || len(j.told) == 0 || j.told[len(j.told)-1] != 3 {
							t.Fatalf("after the change row 3 is told as %v", j.told)
						}
					})
				}
			}
		}
	}
}

// A pause holds while an evaluation is in flight, and what changes meanwhile is
// told once after it.
func TestAPauseIsNotUndoneByAnEvaluation(t *testing.T) {
	for _, step := range []string{"read the revision", "read the rows", "validate", "save the evaluation", "publish the evaluation"} {
		t.Run(step, func(t *testing.T) {
			j := newJourney(t, sqlshape.ModeOccurrence)
			j.register()
			j.onStep = func(name string) {
				if name == step {
					j.onStep = nil
					testutil.FailErr(t, "pause", j.engine.PauseForRoute(t.Context(), j.route(), "w_journey"))
				}
			}
			j.write()
			j.settle()
			if j.onStep != nil {
				t.Fatalf("no evaluation reached %q", step)
			}
			j.write()
			j.boot()
			j.settle()
			if slices.Contains(j.told, 2) {
				t.Fatalf("a paused watch told %v", j.told)
			}
			testutil.FailErr(t, "resume", j.engine.ResumeForRoute(t.Context(), j.route(), "w_journey"))
			j.settle()
			if !slices.Equal(j.told, []int{1, 2}) {
				t.Fatalf("told %v, want rows 1 and 2 once", j.told)
			}
		})
	}
}

// A watch whose first answer is still incomplete has nothing to compare with,
// also when it was paused meanwhile.
func TestResumingBeforeTheFirstAnswerReportsNoRows(t *testing.T) {
	j := newJourney(t, sqlshape.ModeChange)
	j.write()
	j.incomplete = true
	j.register()
	testutil.FailErr(t, "pause", j.engine.PauseForRoute(t.Context(), j.route(), "w_journey"))
	j.incomplete = false
	testutil.FailErr(t, "resume", j.engine.ResumeForRoute(t.Context(), j.route(), "w_journey"))
	j.settle()
	if len(j.told) != 0 {
		t.Fatalf("rows of the first answer are told as changes: %v", j.told)
	}
}

func (j *journey) try(ctx context.Context, id string) (*sqlshape.Refusal, error) {
	_, refusal, err := j.engine.Register(ctx, RegisterInput{
		WatchID: id, Handle: "w_" + id, Route: j.route(), Repeat: true,
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM source", Mode: sqlshape.ModeSatisfied},
	})
	return refusal, err
}

// One subscription whose stored state is damaged ends with its notice and keeps
// no other from going on.
func TestADamagedSubscriptionHoldsUpNoOther(t *testing.T) {
	j := newJourney(t, sqlshape.ModeChange)
	j.register()
	refusal, err := j.try(t.Context(), "damaged")
	testutil.FailErr(t, "register", err)
	if refusal != nil {
		t.Fatalf("register: %v", refusal)
	}
	_, err = j.database.ExecContext(t.Context(), `UPDATE watch_query_subscriptions SET position_json = '{}' WHERE watch_id = 'damaged'`)
	testutil.FailErr(t, "damage", err)
	j.write()
	j.boot()
	j.settle()
	if !slices.Equal(j.told, []int{1}) {
		t.Fatalf("the other subscription told %v, want row 1", j.told)
	}
	fire, ok, err := j.arbiter.Reserve(t.Context(), "w_damaged", j.route())
	testutil.FailErr(t, "reserve", err)
	if !ok || fire.Envelope.TerminalReason != TerminalUnreadable {
		t.Fatalf("the damaged subscription told %+v, want its end", fire.Envelope)
	}
	fire.Release()
}

// A registration that is given up leaves nothing for a restart to bring back.
func TestAGivenUpRegistrationIsNotRestored(t *testing.T) {
	for _, step := range []string{"read the revision", "read the rows", "validate", "save the registration"} {
		t.Run(step, func(t *testing.T) {
			j := newJourney(t, sqlshape.ModeSatisfied)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			j.onStep = func(name string) {
				if name == step {
					cancel()
				}
			}
			if _, err := j.try(ctx, "given-up"); err == nil {
				t.Fatal("a cancelled registration succeeded")
			}
			j.onStep = nil
			j.boot()
			if handles := j.engine.LiveHandles("s"); len(handles) != 0 {
				t.Fatalf("restored %v", handles)
			}
		})
	}
}

func TestASessionHoldsALimitedNumberOfWatches(t *testing.T) {
	j := newJourney(t, sqlshape.ModeSatisfied)
	register := func(id string) error {
		refusal, err := j.try(t.Context(), id)
		if refusal != nil {
			t.Fatalf("register %s: %v", id, refusal)
		}
		return err
	}
	for i := range MaxLiveSubscriptions {
		testutil.FailErr(t, "register", register(fmt.Sprint("n", i)))
	}
	if err := register("one-more"); !errors.Is(err, ErrTooManySubscriptions) {
		t.Fatalf("one more watch gives %v", err)
	}
	testutil.FailErr(t, "cancel", j.engine.Cancel(t.Context(), "n0"))
	testutil.FailErr(t, "register after one ended", register("one-more"))
}

// A subscription whose time is up tells its session once, whether the host runs
// at that moment or starts later.
func TestAnExpiryIsToldOnce(t *testing.T) {
	for _, down := range []bool{false, true} {
		t.Run(fmt.Sprintf("host down %t", down), func(t *testing.T) {
			j := newJourney(t, sqlshape.ModeSatisfied)
			_, refusal, err := j.engine.Register(t.Context(), RegisterInput{
				WatchID: journeyWatch, Handle: "w_journey", Route: j.route(), Repeat: true, ExpiresAt: j.clock.Now().Add(time.Hour),
				Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM source", Mode: j.mode},
			})
			testutil.FailErr(t, "register", err)
			if refusal != nil {
				t.Fatalf("register: %v", refusal)
			}
			if down {
				j.clock.Advance(2 * time.Hour)
				j.boot()
			}
			j.settle()
			j.boot()
			j.settle()
			if len(j.fires) != 1 || j.fires[0].TerminalReason != TerminalExpired {
				t.Fatalf("told %+v, want one expiry", j.fires)
			}
			if handles := j.engine.LiveHandles("s"); len(handles) != 0 {
				t.Fatalf("still live: %v", handles)
			}
		})
	}
}

// A restart ends the program that waits on a query, so its watch goes too. A
// subscription stays.
func TestARestartEndsTheWatchOfAWait(t *testing.T) {
	j := newJourney(t, sqlshape.ModeSatisfied)
	for _, mode := range []DeliveryMode{DeliverToWait, DeliverCollect} {
		_, refusal, err := j.engine.Register(t.Context(), RegisterInput{
			WatchID: string(mode), Handle: "w_" + string(mode), Route: j.route(), DeliveryMode: mode,
			Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM source", Mode: j.mode},
		})
		testutil.FailErr(t, "register", err)
		if refusal != nil {
			t.Fatalf("register: %v", refusal)
		}
	}
	j.boot()
	if handles := j.engine.LiveHandles("s"); !slices.Equal(handles, []string{"w_" + string(DeliverCollect)}) {
		t.Fatalf("live after a restart: %v", handles)
	}
	j.write()
	runUntilIdle(t, j.engine, j.clock)
	for mode, want := range map[DeliveryMode]bool{DeliverToWait: false, DeliverCollect: true} {
		fire, told, err := j.arbiter.Reserve(t.Context(), "w_"+string(mode), j.route())
		testutil.FailErr(t, "reserve", err)
		if told != want {
			t.Errorf("%s told = %t, want %t", mode, told, want)
		}
		if told {
			fire.Release()
		}
	}
}

func TestPauseBeforeTheReadOrCommitKeepsTheChangeForResume(t *testing.T) {
	for _, step := range []string{"read the revision", "save the evaluation"} {
		for _, repeat := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/repeat=%t", step, repeat), func(t *testing.T) {
				j := newJourney(t, sqlshape.ModeSatisfied)
				j.repeats = repeat
				j.register()
				base, _ := j.engine.Subscription(journeyWatch)
				before := base.Position.Clone()
				j.onStep = func(name string) {
					if name == step {
						j.onStep = nil
						testutil.FailErr(t, "pause", j.engine.PauseForRoute(t.Context(), j.route(), "w_journey"))
						if step == "read the revision" {
							j.write()
						}
					}
				}
				if step == "read the revision" {
					j.advance()
				} else {
					j.write()
				}
				j.settle()
				if j.onStep != nil {
					t.Fatalf("did not reach %s", step)
				}
				j.boot()
				j.settle()
				sub, ok := j.engine.Subscription(journeyWatch)
				if !ok || !sub.Paused || sub.Position.AnyAdvanced(before) || len(j.told) != 0 {
					t.Fatalf("paused subscription %+v delivered %v", sub, j.told)
				}
				testutil.FailErr(t, "resume", j.engine.ResumeForRoute(t.Context(), j.route(), "w_journey"))
				j.settle()
				if !slices.Equal(j.told, []int{1}) {
					t.Fatalf("resume delivered %v", j.told)
				}
			})
		}
	}
}
