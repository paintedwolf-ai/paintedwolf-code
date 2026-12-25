package commandrun

import (
	"bytes"
	"encoding/json"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

const watcher = "watcher"

func start(t *testing.T, r *Runner) {
	t.Helper()
	for range staleRetrySteps[len(staleRetrySteps)-1] {
		if r.Step() {
			return
		}
	}
	t.Fatalf("no run starts: %+v", r)
}

func complete(r *Runner, status int) map[string]EndReason {
	return r.Finish(OutcomeCompleted, &Result{ExitStatus: status}, time.Unix(r.Runs, 0))
}

func wantStatus(t *testing.T, r *Runner, id string, status int) {
	t.Helper()
	if got := r.Answers(id); got == nil || got.Result == nil || got.Result.ExitStatus != status {
		t.Fatalf("%s is answered by %+v, want exit status %d", id, got, status)
	}
}

func wantNoAnswer(t *testing.T, r *Runner, id string) {
	t.Helper()
	if got := r.Answers(id); got != nil {
		t.Fatalf("%s is answered by %+v, want nothing", id, got)
	}
}

func TestOnlyACurrentCompletedRunAnswers(t *testing.T) {
	for _, outcome := range []Outcome{OutcomeRefused, OutcomeCanceled, OutcomeResourceLimit, OutcomeIncomplete} {
		t.Run(string(outcome), func(t *testing.T) {
			r := &Runner{}
			r.Subscribe(watcher, DefaultAllowance)
			start(t, r)
			complete(r, 1)
			r.Changed()
			start(t, r)
			r.Finish(outcome, nil, time.Unix(9, 0))
			wantStatus(t, r, watcher, 1)
			if r.Last.Outcome != outcome || r.Last.Result != nil {
				t.Fatalf("last run = %+v, want %s without a result", r.Last, outcome)
			}
			r.Changed()
			start(t, r)
			complete(r, 0)
			wantStatus(t, r, watcher, 0)
		})
	}
	t.Run("overtaken by a change", func(t *testing.T) {
		r := &Runner{}
		r.Subscribe(watcher, DefaultAllowance)
		start(t, r)
		complete(r, 1)
		r.Changed()
		start(t, r)
		r.Changed()
		complete(r, 0)
		wantStatus(t, r, watcher, 1)
		start(t, r)
		complete(r, 0)
		wantStatus(t, r, watcher, 0)
	})
}

func TestASubscriptionIsAnsweredOnlyByALaterRun(t *testing.T) {
	r := &Runner{}
	r.Subscribe("first", DefaultAllowance)
	start(t, r)
	r.Subscribe("during", DefaultAllowance)
	complete(r, 0)
	r.Subscribe("after", DefaultAllowance)
	wantStatus(t, r, "first", 0)
	wantNoAnswer(t, r, "during")
	wantNoAnswer(t, r, "after")
	start(t, r)
	complete(r, 1)
	for _, id := range []string{"first", "during", "after"} {
		wantStatus(t, r, id, 1)
	}
	if r.Runs != 2 || r.Step() {
		t.Fatalf("%d runs served three subscriptions, or another starts without a change", r.Runs)
	}
}

func TestRepeatedFailureEndsEverySubscription(t *testing.T) {
	for name, tc := range map[string]struct {
		runs   int
		end    func(*Runner) map[string]EndReason
		reason EndReason
	}{
		"changes during every run": {len(staleRetrySteps) + 1, func(r *Runner) map[string]EndReason {
			r.Changed()
			return complete(r, 0)
		}, EndUnsettledInputs},
		"a limit in every run": {maxResourceLimits, func(r *Runner) map[string]EndReason {
			return r.Finish(OutcomeResourceLimit, nil, time.Unix(1, 0))
		}, EndResourceLimit},
		"authority lost": {1, func(r *Runner) map[string]EndReason {
			return r.Finish(OutcomeAuthorityLost, nil, time.Unix(1, 0))
		}, EndAuthorityLost},
		"a fault of the host": {1, func(r *Runner) map[string]EndReason {
			return r.Finish(OutcomeHostError, nil, time.Unix(1, 0))
		}, EndHostError},
	} {
		t.Run(name, func(t *testing.T) {
			r := &Runner{}
			r.Subscribe("a", DefaultAllowance)
			r.Subscribe("b", DefaultAllowance)
			for run := 1; ; run++ {
				start(t, r)
				ended := tc.end(r)
				if len(ended) == 0 && run < tc.runs {
					continue
				}
				if run != tc.runs || len(ended) != 2 || ended["a"] != tc.reason || ended["b"] != tc.reason {
					t.Fatalf("after run %d ended = %v, want both for %s after run %d", run, ended, tc.reason, tc.runs)
				}
				break
			}
		})
	}
}

// FuzzRunnerSettles drives one command through arbitrary changes, subscriptions
// and outcomes, stored and read again after each one.
func FuzzRunnerSettles(f *testing.F) {
	for seed := range uint64(64) {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, seed uint64) {
		random := rand.New(rand.NewPCG(seed, 0))
		r := &Runner{}
		ids := []string{"a", "b", "c"}
		after := map[string]int64{}
		outcomes := []Outcome{OutcomeCompleted, OutcomeCompleted, OutcomeCompleted, OutcomeRefused, OutcomeCanceled, OutcomeResourceLimit, OutcomeIncomplete, OutcomeHostError}
		end := func(ended map[string]EndReason) {
			for id := range ended {
				r.Unsubscribe(id)
			}
		}
		for range 200 {
			id := ids[random.IntN(len(ids))]
			switch random.IntN(6) {
			case 0:
				if _, live := r.Subscribers[id]; !live {
					after[id] = r.Runs
					r.Subscribe(id, 1+random.IntN(6))
				}
			case 1:
				r.Unsubscribe(id)
			case 2:
				r.Changed()
			case 3:
				if active := r.Active != nil; r.Step() && active {
					t.Fatal("two runs at once")
				}
			default:
				active, baseline := r.Active, r.Baseline
				outcome := outcomes[random.IntN(len(outcomes))]
				current := active != nil && active.Position == r.Position && outcome == OutcomeCompleted
				end(r.Finish(outcome, &Result{ExitStatus: int(r.Runs)}, time.Unix(r.Runs, 0)))
				if moved := r.Baseline != baseline; moved != current {
					t.Fatalf("%s run, current %t: baseline moved %t", outcome, current, moved)
				}
			}
			for id, subscriber := range r.Subscribers {
				if subscriber.Used > subscriber.Allowance {
					t.Fatalf("%s used %d of %d runs", id, subscriber.Used, subscriber.Allowance)
				}
				if got := r.Answers(id); got != nil && got.Run <= after[id] {
					t.Fatalf("%s, subscribed after run %d, is answered by run %d", id, after[id], got.Run)
				}
			}
			stored, err := json.Marshal(r)
			testutil.FailErr(t, "store runner", err)
			r = &Runner{}
			testutil.FailErr(t, "read runner", json.Unmarshal(stored, r))
		}

		// One last change, then silence: the subscription is answered by a run
		// that has seen it.
		r.Subscribe("last", DefaultAllowance)
		r.Changed()
		for range 15 {
			r.Step()
			end(complete(r, 0))
		}
		if _, live := r.Subscribers["last"]; live && (r.Answers("last") == nil || r.Wanted || r.Active != nil) {
			t.Fatalf("not settled after the last change: %+v", r)
		}
	})
}

func TestDigestTellsOutputsApart(t *testing.T) {
	key := []byte("command")
	digest := func(key []byte, stream Stream, output []byte) string {
		t.Helper()
		if output == nil {
			got, err := Digest(key, stream, nil, 0)
			testutil.FailErr(t, "digest an absent stream", err)
			return got
		}
		got, err := Digest(key, stream, bytes.NewReader(output), int64(len(output)))
		testutil.FailErr(t, "digest output", err)
		return got
	}
	seen := map[string]string{}
	for name, got := range map[string]string{
		"absent":        digest(key, Stdout, nil),
		"empty":         digest(key, Stdout, []byte{}),
		"line":          digest(key, Stdout, []byte("ok\n")),
		"other ending":  digest(key, Stdout, []byte("ok\r\n")),
		"with NUL":      digest(key, Stdout, []byte("ok\n\x00")),
		"other stream":  digest(key, Stderr, []byte("ok\n")),
		"other command": digest([]byte("another"), Stdout, []byte("ok\n")),
	} {
		if other, ok := seen[got]; ok {
			t.Fatalf("%s and %s have one digest", name, other)
		}
		seen[got] = name
	}
	if got, err := Digest(key, Stdout, bytes.NewReader([]byte("cut")), 4); err == nil {
		t.Fatalf("a part of the output has digest %s", got)
	}
}
