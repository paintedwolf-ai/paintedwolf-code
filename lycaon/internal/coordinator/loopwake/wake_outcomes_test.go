//go:build !race

package loopwake_test

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
)

// wakeSources is everything that asks a session for a turn: each anchor that
// can be nudged, and a watch, which brings its own request.
func wakeSources(t *testing.T) map[string]func(*testing.T, *wokenHost) {
	t.Helper()
	catalog, err := anchorcatalog.Load(filepath.Join(configlayout.FindModuleRoot(), "config", "packs", "painted-wolf", "platform", "host", "anchors", "catalog.yaml"))
	testutil.FailErr(t, "load the anchors", err)
	sources := map[string]func(*testing.T, *wokenHost){
		"a watch": func(t *testing.T, h *wokenHost) {
			ask := func() error {
				return h.f.loop.Nudges.RunWatchWake(t.Context(), endingSession, "watch", func(ctx context.Context) error { return h.run(ctx, "") })
			}
			// A watch asks again itself until its request is stored.
			if ask() != nil && h.receipt == "" {
				testutil.FailErr(t, "run the watch again", ask())
			}
		},
	}
	for name := range catalog.IDs {
		id := anchor.ID(name)
		sources[name] = func(t *testing.T, h *wokenHost) {
			h.f.loop.Nudges.Nudge(t.Context(), endingSession, id, id, "subject", anchor.Envelope{})
		}
		if id == anchor.WorkerTaskFinished || id == anchor.ScanFinished {
			sources[name] = func(_ *testing.T, h *wokenHost) { h.f.finish(id, "job-1") }
		}
	}
	return sources
}

// A wake ends only with its turn, whichever step of the store fails on the way.
func TestAWakeHasItsTurnWhicheverStepFails(t *testing.T) {
	t.Parallel()
	sources := wakeSources(t)
	for _, name := range slices.Sorted(maps.Keys(sources)) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachStepFails(t, func(t *testing.T, nth int) bool {
				h := newWokenHost(t)
				h.f.faults.ArmAny(nth)
				sources[name](t, h)
				h.f.join()
				failed := h.f.faults.Fired()
				h.f.faults.Disarm()
				for range 4 {
					h.f.pass()
				}
				if h.turns != 1 {
					t.Errorf("the wake had %d turns", h.turns)
				}
				return failed
			})
		})
	}
}

// Whichever fact about a session is damaged, a wake that does not need it has
// its turn. Of any other the person hears once: it does not keep the session
// busy, and has its turn after the repair.
func TestAWakeOutlastsWhateverIsDamaged(t *testing.T) {
	sources := wakeSources(t)
	delete(sources, "a watch")
	for _, name := range slices.Sorted(maps.Keys(sources)) {
		t.Run(name, func(t *testing.T) {
			healthy := newWokenHost(t)
			sources[name](t, healthy)
			healthy.f.join()
			healthy.f.pass()
			if len(healthy.asked) == 0 {
				t.Fatalf("%s asked the host nothing", name)
			}
			for _, fact := range slices.Sorted(maps.Keys(healthy.asked)) {
				t.Run(fact, func(t *testing.T) {
					h := newWokenHost(t)
					h.damaged = fact
					sources[name](t, h)
					h.f.join()
					for range 3 {
						h.f.pass()
					}
					if h.turns+h.reported != 1 || h.f.loop.Nudges.HasPendingLoopWakes(endingSession) {
						t.Fatalf("turns=%d reported=%d busy=%t", h.turns, h.reported, h.f.loop.Nudges.HasPendingLoopWakes(endingSession))
					}
					reported := h.reported
					h.damaged = ""
					for range 4 {
						h.f.pass()
					}
					if h.turns != 1 || h.reported != reported {
						t.Fatalf("after the repair turns=%d reported=%d", h.turns, h.reported)
					}
				})
			}
		})
	}
}
