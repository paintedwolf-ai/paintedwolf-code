package queryengine

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testutil"
)

// during runs event before the nth step from now on, and reports whether there
// was one.
func (j *journey) during(n int, event func(step string)) (reached func() bool) {
	steps := 0
	j.onStep = func(name string) {
		if steps++; steps == n {
			event(name)
		}
	}
	return func() bool { return steps >= n }
}

// runDue steps the engine until its next work is later than a retry.
func (j *journey) runDue() {
	j.t.Helper()
	for range 100 {
		at, ok := j.engine.NextStep()
		wait := at.Sub(j.clock.Now())
		if !ok || wait > time.Minute {
			// A fire of another view is replaced by the next look, so the engine runs
			// after each one.
			if j.take() {
				continue
			}
			if again, found := j.engine.NextStep(); found == ok && again.Equal(at) {
				return
			}
			continue
		}
		if wait > 0 {
			j.clock.Advance(wait)
		}
		j.engine.StepDueDeadlines(j.t.Context())
		j.engine.StepScheduler(j.t.Context())
	}
	j.t.Fatalf("the engine always has more work; last steps %v", j.names[max(0, len(j.names)-20):])
}

// interrupted runs part and starts the host again if it stops there.
func (j *journey) interrupted(part func()) {
	stopped := func() (stop bool) {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(hostStopped); !ok {
					panic(r)
				}
				stop = true
			}
		}()
		part()
		return false
	}()
	if stopped {
		j.boot()
		part()
	}
}

// A repeating condition on time tells once each time it starts to hold, for as
// long as it lives: whatever falls into the look that tells it, or into the one
// that arms it again, and while another part of the condition goes on holding.
func TestARepeatingConditionOnTimeNeverStops(t *testing.T) {
	const period = 10 * time.Minute
	events := map[string]func(*journey){
		"nothing":        func(*journey) {},
		"the host stops": func(*journey) { panic(hostStopped{}) },
		"a row is added": (*journey).write,
		"a row comes and goes": func(j *journey) {
			j.write()
			j.empty()
		},
		"the source cannot be read in full": func(j *journey) { j.incomplete = true },
	}
	for name, event := range events {
		for _, timeOnly := range []bool{true, false} {
			if timeOnly && name != "nothing" && name != "the host stops" {
				continue
			}
			t.Run(fmt.Sprintf("%s/time only %t", name, timeOnly), func(t *testing.T) {
				for n, reached := 1, true; reached; n++ {
					j := newJourney(t, sqlshape.ModeSatisfied)
					j.repeats, j.elapsed, j.timeOnly = true, period, timeOnly
					j.register()
					j.clock.Advance(period)
					was := j.during(n, func(string) { event(j) })
					j.interrupted(j.runDue)
					reached = was()
					j.onStep = nil

					if j.incomplete {
						j.incomplete = false
						j.advance()
						j.runDue()
					}
					if len(j.fires) == 0 {
						t.Fatalf("step %d: the time was not told", n)
					}
					if !timeOnly {
						// The other part holds longer than one period, then longer than several.
						for _, held := range []time.Duration{period + period/2, 5 * period} {
							if j.rows == 0 {
								j.write()
								j.runDue()
							}
							told := len(j.fires)
							j.write()
							j.runDue()
							j.clock.Advance(held)
							j.runDue()
							if len(j.fires) != told {
								t.Fatalf("step %d: a condition that goes on holding was told %d more times", n, len(j.fires)-told)
							}
							j.empty()
							j.runDue()
							if len(j.fires) != told+1 {
								t.Fatalf("step %d: %v that passed meanwhile were told %d times", n, held, len(j.fires)-told)
							}
						}
					}
					for range 2 {
						told := len(j.fires)
						j.clock.Advance(period)
						j.runDue()
						if len(j.fires) != told+1 {
							t.Fatalf("step %d: one more period was told %d times", n, len(j.fires)-told)
						}
					}
				}
			})
		}
	}
}

// Whatever arrives is followed by a look that starts after it, at whichever step
// of an evaluation it arrives, and in whatever state the watch is.
func TestWhateverArrivesIsLookedAt(t *testing.T) {
	states := map[string]func(*journey){
		"whole":       func(*journey) {},
		"incomplete":  func(j *journey) { j.incomplete = true },
		"unavailable": func(j *journey) { j.failingLooks = 2 },
		"the view changed": func(j *journey) {
			j.visibility = "-other"
		},
		"incomplete and the view changed": func(j *journey) {
			j.incomplete, j.visibility = true, "-other"
		},
	}
	arrivals := map[string]func(*journey){
		"a row": (*journey).write,
		"the rest of the source": func(j *journey) {
			j.incomplete = false
			j.advance()
		},
		"another view": func(j *journey) {
			j.visibility = "-third"
			j.engine.ReconsiderVisibility(j.t.Context())
		},
	}
	for _, mode := range []sqlshape.Mode{sqlshape.ModeSatisfied, sqlshape.ModeChange, sqlshape.ModeOccurrence} {
		for state, enter := range states {
			for arrival, arrive := range arrivals {
				t.Run(fmt.Sprintf("%s/%s/%s", mode, state, arrival), func(t *testing.T) {
					for n, reached := 1, true; reached; n++ {
						j := newJourney(t, mode)
						j.repeats = true
						j.register()
						enter(j)
						j.write()
						before := len(j.names)
						was := j.during(n, func(string) {
							before = len(j.names)
							arrive(j)
						})
						j.runDue()
						// A row that arrives as the revision is read is in that look.
						if reached = was(); reached && !slices.Contains(j.names[before-1:], "read the revision") {
							t.Fatalf("it arrived at step %d (%s) and no look followed: %v", n, j.names[before-1], j.names)
						}
					}
				})
			}
		}
	}
}

// A watch for changes can start without an answer. The first one that it gets is
// what it compares with, and it says so when anything changed meanwhile.
func TestAWatchForChangesThatStartsWithoutAnAnswer(t *testing.T) {
	type start struct {
		begin func(*journey)
		// end lets the source answer. It is nil when it does so by itself.
		end func(*journey)
		why Undecided
	}
	gap := func(reason recordrelations.IncompleteReason) Undecided {
		return Undecided{Incomplete: []Gap{{Relation: "source", Reason: reason}}}
	}
	starts := map[string]start{
		"the source is away": {begin: func(j *journey) { j.failingLooks = 1 }, why: gap(recordrelations.ReasonLedgerUnavailable)},
		"the source is incomplete": {
			begin: func(j *journey) { j.incomplete = true },
			end: func(j *journey) {
				j.incomplete = false
				testutil.FailErr(j.t, "look again", j.engine.ResumeForRoute(j.t.Context(), j.route(), "w_journey"))
			},
			why: gap(recordrelations.ReasonShallowHistory),
		},
		"the source changes": {begin: func(j *journey) {
			j.onStep = func(name string) {
				if name == "validate" {
					j.onStep = nil
					j.write()
				}
			}
		}, why: Undecided{InputsChanging: true}},
	}
	for name, start := range starts {
		for _, moved := range []bool{false, true} {
			for _, restart := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/changed meanwhile %t/restart %t", name, moved, restart), func(t *testing.T) {
					j := newJourney(t, sqlshape.ModeChange)
					j.write()
					start.begin(j)
					j.register()
					if got := j.engine.Undecided("w_journey"); got == nil || !reflect.DeepEqual(*got, start.why) {
						t.Fatalf("the start says %+v, want %+v", got, start.why)
					}
					// The write that spoils the first look is a change since the start.
					told := moved || start.why.InputsChanging
					if moved {
						j.write()
					}
					if restart {
						j.boot()
					}
					if start.end != nil {
						j.settle()
						if len(j.fires) != 0 {
							t.Fatalf("told %v without an answer", j.reasons)
						}
						start.end(j)
					}
					j.settle()
					if got := j.engine.Undecided("w_journey"); got != nil {
						t.Fatalf("after the first answer it still says %+v", *got)
					}
					var want []DeliveryReason
					if told {
						want = []DeliveryReason{DeliveryFirstAnswer}
					}
					if !slices.Equal(j.reasons, want) || told && j.fires[0].ChangesToldFrom == nil {
						t.Fatalf("the first answer is told as %+v, want %v", j.fires, want)
					}
					j.write()
					j.settle()
					if !slices.Equal(j.told, []int{j.rows}) {
						t.Fatalf("the next change is told as %v, want row %d", j.told, j.rows)
					}
				})
			}
		}
	}
}

// A watch that can no longer read all that its answer needs says so once, and
// goes on when it can.
func TestAWatchThatBecomesIncompleteSaysSoOnce(t *testing.T) {
	for _, mode := range []sqlshape.Mode{sqlshape.ModeSatisfied, sqlshape.ModeChange, sqlshape.ModeOccurrence} {
		t.Run(string(mode), func(t *testing.T) {
			j := newJourney(t, mode)
			j.repeats = true
			j.register()
			j.incomplete = true
			for range 3 {
				j.advance()
				j.settle()
			}
			if !slices.Equal(j.reasons, []DeliveryReason{DeliveryIncomplete}) {
				t.Fatalf("told %v, want one notice", j.reasons)
			}
			want := []Gap{{Relation: "source", Reason: recordrelations.ReasonShallowHistory}}
			if fire := j.fires[0]; fire.Complete || !slices.Equal(fire.Incomplete, want) {
				t.Fatalf("the notice says complete=%t, %+v, want %+v", fire.Complete, fire.Incomplete, want)
			}
			j.incomplete = false
			j.write()
			j.settle()
			if !slices.Equal(j.told, []int{1}) {
				t.Fatalf("told %v, want row 1", j.told)
			}
		})
	}
}

// An occurrence is told once, or named as lost once when its source gave it up
// before, also one that was read and is owed again.
func TestAnOccurrenceIsToldOrNamedLost(t *testing.T) {
	for name, state := range map[string]struct {
		evicted []int
		owe     func(*journey)
	}{
		// Rows this wide are slow to read, so only the first owed one is lost here.
		"too much is unread": {[]int{2}, func(j *journey) {
			j.wide = MaxUnreadBytes
			for range 3 {
				j.write()
			}
		}},
		"the reader's view changes": {[]int{1, 2, 3}, func(j *journey) {
			for range 3 {
				j.write()
			}
			j.engine.StepScheduler(j.t.Context())
			j.visibility = "-other"
		}},
	} {
		for _, evicted := range state.evicted {
			t.Run(fmt.Sprintf("%s/%d", name, evicted), func(t *testing.T) {
				lost := 0
				for n, reached := 1, true; reached; n++ {
					j := newJourney(t, sqlshape.ModeOccurrence)
					j.repeats = true
					j.register()
					state.owe(j)
					was := j.during(n, func(string) { j.evicted = evicted })
					j.settle()
					reached, j.onStep = was(), nil
					j.write()
					j.settle()

					for id := 1; id <= j.rows; id++ {
						told, named := 0, 0
						for _, seen := range j.told {
							if seen == id {
								told++
							}
						}
						for _, fire := range j.fires {
							if gap := fire.Overflow; gap != nil && gap.GapFirstSeq <= int64(id) && int64(id) <= gap.GapLastSeq {
								named++
							}
						}
						lost += named
						if told > 1 || named > 1 || told+named == 0 {
							t.Fatalf("given up before step %d: row %d was told %d times and named as lost %d times; %v in %v", n, id, told, named, j.told, j.reasons)
						}
					}
				}
				if lost == 0 {
					t.Fatal("no occurrence was lost")
				}
			})
		}
	}
}
