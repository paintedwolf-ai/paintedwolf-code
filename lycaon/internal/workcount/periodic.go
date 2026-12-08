package workcount

import (
	"context"
	"sync"
	"time"
)

// Periodic loops wake on a fixed period whether or not they find work. Their
// wakes are counted by loop name but do not advance Sequence or signal
// Changed, so an idle engine's snapshot stays still while its loops tick.
var periodicWakes = For("periodic_wakes")

type periodicLoop struct {
	periodMS int64 // shortest period any instance declared
	running  int64
	peak     int64
	// statements is the most store statements one wake of the loop declared.
	statements int64
}

var (
	periodicMu    sync.Mutex
	periodicLoops = map[string]*periodicLoop{}
)

// Periodic is one running instance of a named periodic loop.
type Periodic struct {
	name string
}

// StartPeriodic declares a running instance of the loop name that wakes every
// period. Stop it when the loop returns.
func StartPeriodic(name string, period time.Duration) Periodic {
	periodicMu.Lock()
	defer periodicMu.Unlock()
	loop := periodicLoops[name]
	if loop == nil {
		loop = &periodicLoop{periodMS: period.Milliseconds()}
		periodicLoops[name] = loop
	}
	loop.periodMS = min(loop.periodMS, period.Milliseconds())
	loop.running++
	loop.peak = max(loop.peak, loop.running)
	return Periodic{name: name}
}

// DeclareStatements records the fixed number of store statements one wake of
// the loop runs when it finds no work.
func (p Periodic) DeclareStatements(n int64) {
	periodicMu.Lock()
	defer periodicMu.Unlock()
	loop := periodicLoops[p.name]
	loop.statements = max(loop.statements, n)
}

type loopKey struct{}

// Context labels ctx with the loop, so store statements run under it count
// toward the loop.
func (p Periodic) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, loopKey{}, p.name)
}

// loopStatements counts store statements by the loop labelling their context.
// The store advances Sequence once per statement, so this count does not.
var loopStatements = For("store_statements_by_loop")

// CountStatement attributes one store statement to the loop labelling ctx.
func CountStatement(ctx context.Context) {
	if ctx == nil {
		return
	}
	if name, ok := ctx.Value(loopKey{}).(string); ok {
		loopStatements.counter(name).Add(1)
	}
}

// Wake counts one wake of the loop.
func (p Periodic) Wake() { periodicWakes.counter(p.name).Add(1) }

// scheduledWakes counts wakes a periodic loop armed earlier than its period
// for due work; they are counted work and advance Sequence.
var scheduledWakes = For("scheduled_wakes")

// WakeAfter counts a wake of a timer armed for delay: a periodic wake when the
// delay is the loop's period or longer, otherwise a scheduled wake.
func (p Periodic) WakeAfter(delay, period time.Duration) {
	if delay >= period {
		p.Wake()
		return
	}
	scheduledWakes.Inc(p.name)
}

// Stop ends this instance.
func (p Periodic) Stop() {
	periodicMu.Lock()
	defer periodicMu.Unlock()
	periodicLoops[p.name].running--
}

// PeriodicGauges reports each declared loop's shortest period in milliseconds,
// its peak number of concurrent instances, and the store statements one wake
// declares (zero when undeclared).
func PeriodicGauges() (periodMS, peakInstances, statementsPerWake map[string]int64) {
	periodicMu.Lock()
	defer periodicMu.Unlock()
	periodMS, peakInstances = make(map[string]int64, len(periodicLoops)), make(map[string]int64, len(periodicLoops))
	statementsPerWake = make(map[string]int64, len(periodicLoops))
	for name, loop := range periodicLoops {
		periodMS[name], peakInstances[name], statementsPerWake[name] = loop.periodMS, loop.peak, loop.statements
	}
	return periodMS, peakInstances, statementsPerWake
}
