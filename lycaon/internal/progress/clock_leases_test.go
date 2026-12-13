package progress

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// clockModel is the oracle for one root: runs, person waits and host-owed
// waits by activity ID.
type clockModel struct {
	runs    int
	waiting int
	leases  map[string]waitLease
}

func (m *clockModel) running() bool { return m.runs > 0 || len(m.leases) > 0 }

type clockOp struct {
	name string
	// apply drives the clock and returns the edges it reported; change updates
	// the oracle and returns the activity IDs it expects released unclosed.
	apply  func(root string) (started, stopped bool, unclosed []string)
	change func(m *clockModel) []string
}

var (
	clockSessions = []string{"root", "child"}
	clockLeaseIDs = []string{"wait-1", "wait-2", "wait-3"}
)

func randomClockOp(rng *rand.Rand) clockOp {
	session := clockSessions[rng.IntN(len(clockSessions))]
	id := clockLeaseIDs[rng.IntN(len(clockLeaseIDs))]
	switch rng.IntN(8) {
	case 0:
		return clockOp{
			name:   "run starts",
			apply:  func(root string) (bool, bool, []string) { return TurnStarted(root), false, nil },
			change: func(m *clockModel) []string { m.runs++; return nil },
		}
	case 1:
		return clockOp{
			name:  "run finishes",
			apply: func(root string) (bool, bool, []string) { return false, TurnFinished(root), nil },
			change: func(m *clockModel) []string {
				m.runs = max(m.runs-1, 0)
				return nil
			},
		}
	case 2, 3:
		// Opening, report-pending and delivering edges all arrive as active.
		return clockOp{
			name:  "active edge " + id + " for " + session,
			apply: func(root string) (bool, bool, []string) { return LeaseOpened(root, id, session), false, nil },
			change: func(m *clockModel) []string {
				if _, ok := m.leases[id]; !ok {
					m.leases[id] = waitLease{sessionID: session}
				}
				return nil
			},
		}
	case 4:
		return clockOp{
			name:  "done edge " + id,
			apply: func(root string) (bool, bool, []string) { LeaseClosed(root, id); return false, false, nil },
			change: func(m *clockModel) []string {
				if entry, ok := m.leases[id]; ok {
					entry.closed = true
					m.leases[id] = entry
				}
				return nil
			},
		}
	case 5:
		return clockOp{
			name: "successor run releases closed waits of " + session,
			apply: func(root string) (bool, bool, []string) {
				stopped, unclosed := ReleaseSessionLeases(root, session, true)
				return false, stopped, unclosed
			},
			change: func(m *clockModel) []string { return releaseModelLeases(m, session, true) },
		}
	case 6:
		return clockOp{
			name: "session " + session + " settles idle",
			apply: func(root string) (bool, bool, []string) {
				stopped, unclosed := ReleaseSessionLeases(root, session, false)
				return false, stopped, unclosed
			},
			change: func(m *clockModel) []string { return releaseModelLeases(m, session, false) },
		}
	default:
		if rng.IntN(2) == 0 {
			return clockOp{
				name:   "person wait starts",
				apply:  func(root string) (bool, bool, []string) { WaitStarted(root); return false, false, nil },
				change: func(m *clockModel) []string { m.waiting++; return nil },
			}
		}
		return clockOp{
			name:  "person wait ends",
			apply: func(root string) (bool, bool, []string) { WaitFinished(root); return false, false, nil },
			change: func(m *clockModel) []string {
				m.waiting = max(m.waiting-1, 0)
				return nil
			},
		}
	}
}

func releaseModelLeases(m *clockModel, session string, closedOnly bool) []string {
	var unclosed []string
	for _, id := range slices.Sorted(maps.Keys(m.leases)) {
		entry := m.leases[id]
		if entry.sessionID != session || (closedOnly && !entry.closed) {
			continue
		}
		if !entry.closed {
			unclosed = append(unclosed, id)
		}
		delete(m.leases, id)
	}
	return unclosed
}

// liveSpans reads the turn and work spans at the current instant.
func liveSpans(root string) (active, work int64) {
	clocks.mu.Lock()
	defer clocks.mu.Unlock()
	st := clocks.by[root]
	if st == nil {
		return 0, 0
	}
	now := time.Now()
	return st.turn.elapsedMs(now), st.work.elapsedMs(now)
}

// Generated interleavings of runs, host-owed wait edges (done before and after
// the successor run), session settlement and person waits.
func TestClockRunsExactlyWhileARunOrAHostOwedWaitCounts(t *testing.T) {
	for seed := range uint64(256) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := t.Name()
				t.Cleanup(func() { ForgetClock(root) })
				rng := rand.New(rand.NewPCG(seed, 0x5eed))
				model := &clockModel{leases: map[string]waitLease{}}
				for step := range 80 {
					checkClockStep(t, root, step, model, randomClockOp(rng))
					advance := time.Duration(rng.IntN(4)) * time.Second
					beforeActive, beforeWork := liveSpans(root)
					time.Sleep(advance)
					afterActive, afterWork := liveSpans(root)
					wantActive, wantWork := int64(0), int64(0)
					if model.running() {
						wantActive = advance.Milliseconds()
						if model.waiting == 0 {
							wantWork = wantActive
						}
					}
					if afterActive-beforeActive != wantActive || afterWork-beforeWork != wantWork {
						t.Fatalf("step %d: over %s active grew %d ms and work %d ms, want %d and %d (model %+v)",
							step, advance, afterActive-beforeActive, afterWork-beforeWork, wantActive, wantWork, model)
					}
				}
			})
		})
	}
}

func checkClockStep(t *testing.T, root string, step int, model *clockModel, op clockOp) {
	t.Helper()
	was := model.running()
	beforeActive, beforeWork := liveSpans(root)
	started, stopped, unclosed := op.apply(root)
	wantUnclosed := op.change(model)
	is := model.running()
	if started != (!was && is) || stopped != (was && !is) {
		t.Fatalf("step %d %s: edges started=%v stopped=%v, want running %v -> %v", step, op.name, started, stopped, was, is)
	}
	if !slices.Equal(unclosed, wantUnclosed) {
		t.Fatalf("step %d %s: released unclosed %v, want %v", step, op.name, unclosed, wantUnclosed)
	}
	clock := Clock(root)
	if clock.Running() != is {
		t.Fatalf("step %d %s: running = %v, want %v (model %+v)", step, op.name, clock.Running(), is, model)
	}
	if stopped && !clock.SettledAt.Equal(time.Now()) {
		t.Fatalf("step %d %s: stop edge settled at %s, want now", step, op.name, clock.SettledAt)
	}
	afterActive, afterWork := liveSpans(root)
	if afterActive != beforeActive || afterWork != beforeWork {
		t.Fatalf("step %d %s: an edge moved banked time from %d/%d ms to %d/%d ms",
			step, op.name, beforeActive, beforeWork, afterActive, afterWork)
	}
}
