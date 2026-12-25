package queryengine

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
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
		"whole":      func(*journey) {},
		"incomplete": func(j *journey) { j.incomplete = true },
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
		"a newer catalog": func(j *journey) {
			j.engine.SignalAdvance(AdvanceEvent{Kind: AdvanceCatalog, CatalogVersion: 7})
		},
		"another view": func(j *journey) {
			j.visibility = "-third"
			route := j.route()
			j.engine.SignalAdvance(AdvanceEvent{Kind: AdvanceVisibility, VisibilityReason: VisReadGrantChanged, NewRoute: &route})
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
