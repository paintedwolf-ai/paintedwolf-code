package commandrun

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/pathreads"
	"github.com/lycaon/lycaon/internal/testutil"
)

// memoryStore keeps runners the way a database does, through their stored form.
type memoryStore struct {
	mu   sync.Mutex
	rows map[string]Stored
}

func (s *memoryStore) Load(context.Context) ([]Stored, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Stored
	for _, row := range s.rows {
		out = append(out, row)
	}
	return out, nil
}

func (s *memoryStore) Save(_ context.Context, row Stored) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[row.Key] = row
	return nil
}

func (s *memoryStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, key)
	return nil
}

// world is a file, a command that passes when the file says so, and a host.
type world struct {
	host   *Host
	store  *memoryStore
	target Target
	file   string

	mu       sync.Mutex
	runs     int
	active   int
	mostRuns int
	// during happens inside a run, after the command read the file.
	during func(ctx context.Context, run int)
	follow error
}

func newWorld(t *testing.T) *world {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve root", err)
	w := &world{store: &memoryStore{rows: map[string]Stored{}}, file: filepath.Join(root, "input"), target: Target{ProjectID: "p", SessionID: "s", OwnerID: "s", Command: "check"}}
	w.during = func(context.Context, int) {}
	w.write(t, "fail")
	w.host = w.newHost()
	return w
}

func (w *world) newHost() *Host {
	return NewHost(Config{
		Run: w.run, Store: w.store, Now: time.Now,
		Follow:   func(string, Target, []string) error { return w.follow },
		Unfollow: func(string) {},
		Advanced: func(Target) {},
	})
}

func (w *world) write(t *testing.T, content string) {
	t.Helper()
	// A replaced file has another identity, so two writes in one clock tick
	// differ.
	next := w.file + ".next"
	testutil.FailErr(t, "write", os.WriteFile(next, []byte(content), 0o600))
	testutil.FailErr(t, "replace", os.Rename(next, w.file))
}

func (w *world) edit(t *testing.T, content string) {
	t.Helper()
	w.write(t, content)
	w.host.Changed(Change{ProjectID: "p", Written: []string{w.file}})
}

func (w *world) run(ctx context.Context, _ Target, _ string) Ran {
	w.mu.Lock()
	w.runs++
	run := w.runs
	w.active++
	w.mostRuns = max(w.mostRuns, w.active)
	during := w.during
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.active--
		w.mu.Unlock()
	}()
	if err := pathreads.From(ctx).Entry(w.file); err != nil {
		return Ran{Outcome: OutcomeRefused}
	}
	content, err := os.ReadFile(w.file)
	during(ctx, run)
	if ctx.Err() != nil || err != nil {
		return Ran{Outcome: OutcomeCanceled}
	}
	status := 1
	if string(content) == "pass" {
		status = 0
	}
	return Ran{Outcome: OutcomeCompleted, Result: &Result{ExitStatus: status}}
}

func (w *world) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.runs
}

func (w *world) start(t *testing.T) (stop func()) {
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	host := w.host
	go func() { done <- host.Run(ctx) }()
	return func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("host ended with %v", err)
		}
	}
}

func settled() { time.Sleep(time.Minute); synctest.Wait() }

func status(view View) int {
	if view.Row == nil {
		return -1
	}
	return view.Row.Baseline.Result.ExitStatus
}

func TestACommandRunsForItsSubscriptionsAndForChangesToWhatItRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		defer w.start(t)()
		if w.host.Observed(w.target) != nil {
			t.Error("a target without a subscription has a row")
		}
		settled()
		if w.count() != 0 {
			t.Fatal("a read caused a run")
		}
		w.host.Subscribe("one", w.target, 100)
		settled()
		if got := status(w.host.Subscribe("one", w.target, 100)); got != 1 || w.count() != 1 {
			t.Fatalf("status %d after %d runs, want 1 after one run", got, w.count())
		}
		w.host.Changed(Change{ProjectID: "p", Written: []string{w.file + ".other"}})
		w.host.Changed(Change{ProjectID: "other", Unknown: true})
		settled()
		if w.count() != 1 {
			t.Error("a change to something else caused a run")
		}
		w.edit(t, "pass")
		settled()
		if got := status(w.host.Subscribe("one", w.target, 100)); got != 0 || w.count() != 2 {
			t.Errorf("status %d after %d runs, want 0 after two runs", got, w.count())
		}
	})
}

func TestAnEditDuringARunNeverShowsTheOldResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.write(t, "pass")
		w.during = func(_ context.Context, run int) {
			if run == 1 {
				w.write(t, "fail") // No notice comes, as when an event is lost.
			}
		}
		defer w.start(t)()
		w.host.Subscribe("one", w.target, 100)
		settled()
		if got := status(w.host.Subscribe("one", w.target, 100)); got != 1 || w.count() != 2 {
			t.Errorf("status %d after %d runs, want 1 from the second run", got, w.count())
		}
	})
}

func TestAProjectThatNeverSettlesEndsTheSubscription(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.during = func(_ context.Context, run int) { w.write(t, "pass") }
		defer w.start(t)()
		w.host.Subscribe("one", w.target, 100)
		settled()
		if view := w.host.Subscribe("one", w.target, 100); view.Ends != EndUnsettledInputs || w.count() != len(staleRetrySteps)+1 {
			t.Errorf("view %+v after %d runs", view, w.count())
		}
		w.edit(t, "fail")
		settled()
		if w.count() != len(staleRetrySteps)+1 {
			t.Error("a command ran for a subscription that ended")
		}
	})
}

func TestTheLastAllowedRunIsSeenBeforeTheEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.write(t, "pass")
		defer w.start(t)()
		w.host.Subscribe("one", w.target, 1)
		settled()
		view := w.host.Subscribe("one", w.target, 1)
		if status(view) != 0 {
			t.Fatalf("the last run is not seen: %+v", view)
		}
		if again := w.host.Subscribe("one", w.target, 1); status(again) != 0 {
			t.Error("an evaluation that did not finish lost the last run")
		}
		w.host.Seen("one", view)
		if view = w.host.Subscribe("one", w.target, 1); view.Ends != EndRunLimit {
			t.Errorf("the subscription goes on: %+v", view)
		}
	})
}

func TestNothingRunsAfterTheLastSubscriptionIsGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		stopped := make(chan struct{})
		w.during = func(ctx context.Context, _ int) {
			<-ctx.Done()
			close(stopped)
		}
		defer w.start(t)()
		w.host.Subscribe("one", w.target, 100)
		synctest.Wait()
		w.host.Release(func(string) bool { return false })
		<-stopped
		w.edit(t, "pass")
		settled()
		if w.count() != 1 || len(w.store.rows) != 0 {
			t.Errorf("%d runs and %d stored runners are left", w.count(), len(w.store.rows))
		}
	})
}

func TestARestartKeepsTheAllowanceAndRunsAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		stop := w.start(t)
		w.host.Subscribe("one", w.target, 2)
		settled()
		stop()
		w.write(t, "pass") // Nobody told the host.
		w.host = w.newHost()
		testutil.FailErr(t, "restore", w.host.Restore(t.Context()))
		defer w.start(t)()
		settled()
		view := w.host.Subscribe("one", w.target, 2)
		if status(view) != 0 {
			t.Fatalf("the change is missed: %+v", view)
		}
		w.host.Seen("one", view)
		if view = w.host.Subscribe("one", w.target, 2); view.Ends != EndRunLimit {
			t.Errorf("the restart renewed the allowance: %+v", view)
		}
	})
}

func TestAProjectRunsAtMostTwoCommandsAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.during = func(context.Context, int) { time.Sleep(time.Second) }
		defer w.start(t)()
		targets := map[string]Target{}
		for _, id := range []string{"a", "b", "c", "d", "e"} {
			target := w.target
			target.Command = id
			targets[id] = target
			w.host.Subscribe(id, target, 100)
		}
		settled()
		for id, target := range maps.All(targets) {
			if status(w.host.Subscribe(id, target, 100)) != 1 {
				t.Errorf("command %s did not run", id)
			}
		}
		if w.mostRuns != runsPerProject {
			t.Errorf("%d commands ran at once", w.mostRuns)
		}
	})
}

func TestAReadThatCannotBeFollowedEndsTheSubscription(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.follow = errors.New("too many")
		defer w.start(t)()
		w.host.Subscribe("one", w.target, 100)
		settled()
		view := w.host.Subscribe("one", w.target, 100)
		w.host.Seen("one", view)
		if view = w.host.Subscribe("one", w.target, 100); view.Ends != EndTooManyInputs {
			t.Errorf("view %+v", view)
		}
	})
}

func TestAResultNoNoticeComesForEndsTheSubscription(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.during = func(ctx context.Context, _ int) { pathreads.From(ctx).Unfollowed() }
		defer w.start(t)()
		w.host.Subscribe("one", w.target, 100)
		settled()
		view := w.host.Subscribe("one", w.target, 100)
		w.host.Seen("one", view)
		if view = w.host.Subscribe("one", w.target, 100); view.Ends != EndUnfollowed {
			t.Errorf("view %+v", view)
		}
	})
}
