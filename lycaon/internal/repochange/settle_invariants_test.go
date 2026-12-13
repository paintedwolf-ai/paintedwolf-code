package repochange

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestSettleProvenNeverWaitsOnClock verifies I1: over generated write and
// settle call interleavings on a real watched root with a provable barrier,
// SettleStatus reports SettleQuiet and invokes the debouncer's timed wait zero
// times.
func TestSettleProvenNeverWaitsOnClock(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()

	r := newWatcherRegistry()
	t.Cleanup(r.CloseAll)

	var waits atomic.Int64
	r.debounce.mu.Lock()
	r.debounce.wait = func(waitCtx context.Context, d time.Duration) bool {
		waits.Add(1)
		return waitTimer(waitCtx, d)
	}
	r.debounce.mu.Unlock()

	r.Ensure(ctx, root)
	r.Seed(ctx, root, []WatchDirectory{{Path: root, EntryCount: 0}})
	testutil.WaitFor(t, "watcher coverage complete", func() bool { return r.Coverage(root).Complete })

	wantStatus := SettleQuiet
	if !PlatformBarrierOrdered {
		wantStatus = SettleUnproven
	}
	if got := r.SettleStatus(ctx, root, 5*time.Second); got != wantStatus {
		t.Fatalf("initial SettleStatus = %v, want %v", got, wantStatus)
	}

	rng := rand.New(rand.NewPCG(101, 202))
	live := []string{}
	seq := 0

	for step := range 24 {
		writes := rng.IntN(4)
		for range writes {
			seq++
			op := rng.IntN(4)
			switch {
			case op == 0 || len(live) == 0:
				name := fmt.Sprintf("f_%03d.go", seq)
				if rng.IntN(3) == 0 {
					name = filepath.Join(fmt.Sprintf("sub_%d", rng.IntN(3)), name)
				}
				full := filepath.Join(root, name)
				testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(full), 0o755))
				testutil.FailErr(t, "create", os.WriteFile(full, []byte(fmt.Sprintf("package p // %d\n", seq)), 0o600))
				live = append(live, name)
			case op == 1:
				idx := rng.IntN(len(live))
				full := filepath.Join(root, live[idx])
				testutil.FailErr(t, "modify", os.WriteFile(full, []byte(fmt.Sprintf("package p // mod %d\n", seq)), 0o600))
			case op == 2:
				idx := rng.IntN(len(live))
				oldRel := live[idx]
				newRel := fmt.Sprintf("renamed_%03d.go", seq)
				testutil.FailErr(t, "rename", os.Rename(filepath.Join(root, oldRel), filepath.Join(root, newRel)))
				live[idx] = newRel
			default:
				idx := rng.IntN(len(live))
				testutil.FailErr(t, "remove", os.Remove(filepath.Join(root, live[idx])))
				live = append(live[:idx], live[idx+1:]...)
			}
		}
		if got := r.SettleStatus(ctx, root, 5*time.Second); got != wantStatus {
			t.Fatalf("step %d: SettleStatus = %v, want %v", step, got, wantStatus)
		}
	}
	if got := waits.Load(); got != 0 {
		t.Fatalf("timed waits taken on proven root = %d, want 0", got)
	}
}

// TestSettleUnwatchedNeverReportsQuietAndDeliversBursts verifies I13: across
// generated registry states where a root has no live watcher (nil registry,
// never started, on-demand root, closed root, closed registry, mid-replacement),
// SettleStatus never returns SettleQuiet, takes zero timed waits, and delivers
// any burst notified before the call before returning.
func TestSettleUnwatchedNeverReportsQuietAndDeliversBursts(t *testing.T) {
	ctx := t.Context()

	t.Run("nil registry", func(t *testing.T) {
		var r *watcherRegistry
		got := r.SettleStatus(ctx, t.TempDir(), time.Second)
		if got != SettleUnwatched {
			t.Fatalf("nil registry SettleStatus = %v, want SettleUnwatched", got)
		}
	})

	type stateKind int
	const (
		stateNeverStarted stateKind = iota
		stateOnDemand
		stateClosedRoot
		stateClosedRegistry
		stateMidReplacement
		stateKindCount
	)

	rng := rand.New(rand.NewPCG(1301, 1302))
	for trial := range 20 {
		kind := stateKind(trial % int(stateKindCount))
		r := newWatcherRegistry()
		t.Cleanup(r.CloseAll)
		// Hold debounce far in the future so delivery only happens via expedite.
		r.debounce.mu.Lock()
		r.debounce.delay = time.Hour
		r.debounce.mu.Unlock()

		var waits atomic.Int64
		r.debounce.mu.Lock()
		r.debounce.wait = func(waitCtx context.Context, d time.Duration) bool {
			waits.Add(1)
			return waitTimer(waitCtx, d)
		}
		r.debounce.mu.Unlock()

		root := t.TempDir()
		expectBurst := true
		switch kind {
		case stateNeverStarted:
			// Do not call Ensure.
		case stateOnDemand:
			t.Setenv(configdir.EnvConfigDir, root)
			if !sourcescope.ObservedOnDemand(root) {
				t.Fatalf("control-plane root %q is not observed on-demand", root)
			}
			r.Ensure(ctx, root)
		case stateClosedRoot:
			r.Ensure(ctx, root)
			r.CloseRoot(root)
			r.debounce.flush(ctx)
		case stateClosedRegistry:
			r.Ensure(ctx, root)
			r.CloseAll()
			expectBurst = false // CloseAll retires and seals the debouncer.
		case stateMidReplacement:
			key, err := filepath.Abs(root)
			testutil.FailErr(t, "abs root", err)
			r.mu.Lock()
			r.replacing[key] = &replacementFence{}
			r.mu.Unlock()
		case stateKindCount:
			t.Fatalf("unexpected sentinel stateKind %d", kind)
		}

		wantPaths := map[string]bool{}
		var deliveredMu sync.Mutex
		deliveredPaths := map[string]bool{}
		canonicalRoot := canonicalDir(root)
		unregister := RegisterObserver(func(_ context.Context, ev Event) {
			if canonicalDir(ev.ProjectDir) != canonicalRoot {
				return
			}
			deliveredMu.Lock()
			for _, ch := range ev.Changes {
				deliveredPaths[ch.Path] = true
			}
			deliveredMu.Unlock()
		})
		t.Cleanup(unregister)

		if expectBurst {
			burstLen := 1 + rng.IntN(5)
			changes := make([]WorktreeChange, 0, burstLen)
			for i := range burstLen {
				p := fmt.Sprintf("tool_%d_%d.go", trial, i)
				wantPaths[p] = true
				changes = append(changes, WorktreeChange{Path: p, Kind: WorktreeChangeContent})
			}
			r.debounce.NotifyWorktreeChanges(ctx, root, changes, SourceMutation)
		}

		got := r.SettleStatus(ctx, root, 2*time.Second)
		unregister()

		if got == SettleQuiet {
			t.Fatalf("trial %d (state %d): SettleStatus returned SettleQuiet for unwatched root", trial, kind)
		}
		if got != SettleUnwatched {
			t.Fatalf("trial %d (state %d): SettleStatus = %v, want SettleUnwatched", trial, kind, got)
		}
		if w := waits.Load(); w != 0 {
			t.Fatalf("trial %d (state %d): timed waits = %d, want 0", trial, kind, w)
		}
		if expectBurst {
			deliveredMu.Lock()
			for p := range wantPaths {
				if !deliveredPaths[p] {
					deliveredMu.Unlock()
					t.Fatalf("trial %d (state %d): notified path %q not delivered before SettleStatus returned (got=%v)", trial, kind, p, deliveredPaths)
				}
			}
			deliveredMu.Unlock()
		}
	}
}

// TestSettleSlowObserverCannotHoldCanceledSettle verifies I14: with an observer
// that blocks until released, a settle whose context is canceled returns
// SettleUnsettled while the observer is still blocked, and the blocked delivery
// completes after release.
func TestSettleSlowObserverCannotHoldCanceledSettle(t *testing.T) {
	for _, watched := range []bool{false, true} {
		name := "unwatched"
		if watched {
			name = "watched"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			r := newWatcherRegistry()
			t.Cleanup(r.CloseAll)

			if watched {
				r.Ensure(ctx, root)
				r.Seed(ctx, root, []WatchDirectory{{Path: root, EntryCount: 0}})
				testutil.WaitFor(t, "watcher coverage complete", func() bool { return r.Coverage(root).Complete })
				wantInitial := SettleQuiet
				if !PlatformBarrierOrdered {
					wantInitial = SettleUnproven
				}
				if got := r.SettleStatus(ctx, root, 5*time.Second); got != wantInitial {
					t.Fatalf("initial settle = %v, want %v", got, wantInitial)
				}
			}

			// Hold debounce so expedite starts the delivery on its own goroutine.
			r.debounce.mu.Lock()
			r.debounce.delay = time.Hour
			r.debounce.mu.Unlock()

			entered := make(chan struct{})
			release := make(chan struct{})
			observerDone := make(chan struct{})
			var once sync.Once
			canonicalRoot := canonicalDir(root)
			unregister := RegisterObserver(func(_ context.Context, ev Event) {
				if canonicalDir(ev.ProjectDir) != canonicalRoot {
					return
				}
				once.Do(func() {
					close(entered)
					<-release
					close(observerDone)
				})
			})
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
				unregister()
			})

			r.debounce.NotifyWorktreeChanges(ctx, root, []WorktreeChange{{Path: "blocked.go", Kind: WorktreeChangeContent}}, SourceMutation)

			settleCtx, cancel := context.WithCancel(ctx)
			resultCh := make(chan SettleStatus, 1)
			go func() {
				resultCh <- r.SettleStatus(settleCtx, root, time.Hour)
			}()

			awaitDeliveryEntered(t, entered, func() {
				select {
				case <-release:
				default:
					close(release)
				}
				unregister()
			})
			cancel()

			got := <-resultCh
			if got != SettleUnsettled {
				t.Fatalf("canceled SettleStatus = %v, want SettleUnsettled", got)
			}
			select {
			case <-observerDone:
				t.Fatal("observer finished before release")
			default:
			}

			close(release)
			<-observerDone
		})
	}
}
