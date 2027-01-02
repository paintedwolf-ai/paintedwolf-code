package loopguard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A refusal is counted against the state it was given in. Another state or an
// unknown state starts the count again, and an unreadable state counts as unknown
// unless the context was canceled.
func TestRefusalsCountOnlyInOneOutsideState(t *testing.T) {
	g := NewMemoryDoomLoopGuard()
	state, known, failure := "first", true, error(nil)
	g.SetOutsideStateResolver(func(context.Context, string) (string, bool, error) { return state, known, failure })
	args, responses := map[string]any{"command": "touch /x"}, 0
	allowed := func() bool {
		t.Helper()
		got, _, _, err := g.Check(t.Context(), "s", "check", "command", args, true, nil)
		testutil.FailErr(t, "check", err)
		return got
	}
	refuse := func() {
		t.Helper()
		responses++
		testutil.FailErr(t, "record refusal", g.RecordAttempt(t.Context(), "s", fmt.Sprint(responses), "command", args, &api.InvocationFailure{Code: "SANDBOX_TRY_WRITE_ROOT"}, false))
	}
	for _, next := range []string{"second", "third"} {
		for range DoomLoopMaxSameCodeRejects {
			if !allowed() {
				t.Fatalf("stopped early in state %q", state)
			}
			refuse()
		}
		if allowed() {
			t.Fatalf("not stopped in state %q", state)
		}
		state = next
	}
	refuse()
	state = "fourth"
	for range DoomLoopMaxSameCodeRejects {
		if !allowed() {
			t.Fatal("refusals of two states were added up")
		}
		refuse()
	}
	// When it is unknown whether something changed at check time, the call passes.
	known = false
	if !allowed() {
		t.Fatal("unknown outside state at check time stopped the call")
	}
	// Repeated refusals while the outside state is unknown never stop the call.
	for range DoomLoopMaxSameCodeRejects + 1 {
		refuse()
		if !allowed() {
			t.Fatal("unknown outside state at refusal time stopped the call")
		}
	}
	// Once the outside state is known again, counting starts fresh in that state.
	known, state = true, "fifth"
	for range DoomLoopMaxSameCodeRejects {
		if !allowed() {
			t.Fatal("refusal after unknown state was stopped early")
		}
		refuse()
	}
	if allowed() {
		t.Fatal("not stopped in known state after unknown state")
	}

	// Non-canceled errors (e.g. unreadable folder or busy database) count as unknown
	// and log a warning rather than failing the call or turn.
	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	failure = errors.New("unreadable")
	if got, _, _, err := g.Check(t.Context(), "s", "check", "command", args, true, nil); !got || err != nil {
		t.Fatalf("unread state in Check: allowed=%t err=%v, want allowed=true err=nil", got, err)
	}
	responses++
	if err := g.RecordAttempt(t.Context(), "s", fmt.Sprint(responses), "command", args, &api.InvocationFailure{Code: "SANDBOX_TRY_WRITE_ROOT"}, false); err != nil {
		t.Fatalf("unread state in RecordAttempt: err=%v, want nil", err)
	}
	if !strings.Contains(logBuf.String(), "outside state unread") {
		t.Fatalf("expected warning log for unread outside state, got %q", logBuf.String())
	}

	// A canceled context still propagates its error from Check and RecordAttempt.
	failure = nil
	known, state = true, "sixth"
	for range DoomLoopMaxSameCodeRejects {
		refuse()
	}
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, _, _, err := g.Check(canceledCtx, "s", "check", "command", args, true, nil); got || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Check: allowed=%t err=%v, want context.Canceled", got, err)
	}
	responses++
	if err := g.RecordAttempt(canceledCtx, "s", fmt.Sprint(responses), "command", args, &api.InvocationFailure{Code: "SANDBOX_TRY_WRITE_ROOT"}, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled RecordAttempt: err=%v, want context.Canceled", err)
	}

	// Even if ctx is canceled during the resolver call itself, the error propagates.
	midCtx, midCancel := context.WithCancel(t.Context())
	g.SetOutsideStateResolver(func(context.Context, string) (string, bool, error) {
		midCancel()
		return "", false, context.Canceled
	})
	if got, _, _, err := g.Check(midCtx, "s", "check", "command", args, true, nil); got || !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-read canceled Check: allowed=%t err=%v, want context.Canceled", got, err)
	}
}

// Outside state is read only when a refusal is about to count as a repeat, never on
// non-refusal calls or on a first refusal.
func TestOutsideStateIsReadOnlyOnRepeatedRefusals(t *testing.T) {
	g := NewMemoryDoomLoopGuard()
	reads := 0
	g.SetOutsideStateResolver(func(context.Context, string) (string, bool, error) {
		reads++
		return "stable", true, nil
	})
	args := map[string]any{"command": "touch /x"}

	// Non-refusal calls never read outside state.
	testutil.FailErr(t, "ok", g.RecordAttempt(t.Context(), "s", "r1", "command", map[string]any{"command": "ls"}, nil, true))
	testutil.FailErr(t, "unchanged", g.RecordUnchanged(t.Context(), "s", "r2", "command", map[string]any{"command": "cat a.go"}))
	if reads != 0 {
		t.Fatalf("reads after non-refusals = %d, want 0", reads)
	}

	// First refusal does not read outside state.
	testutil.FailErr(t, "first refusal", g.RecordAttempt(t.Context(), "s", "r3", "command", args, &api.InvocationFailure{Code: "SANDBOX_TRY_WRITE_ROOT"}, false))
	if reads != 0 {
		t.Fatalf("reads after first refusal = %d, want 0", reads)
	}
	allowed, _, _, err := g.Check(t.Context(), "s", "r4", "command", args, true, nil)
	testutil.FailErr(t, "check after first", err)
	if !allowed || reads != 0 {
		t.Fatalf("check after first refusal: allowed=%t reads=%d, want true, 0", allowed, reads)
	}

	// Second refusal counts as a repeat and reads outside state once.
	testutil.FailErr(t, "second refusal", g.RecordAttempt(t.Context(), "s", "r4", "command", args, &api.InvocationFailure{Code: "SANDBOX_TRY_WRITE_ROOT"}, false))
	if reads != 1 {
		t.Fatalf("reads after second refusal = %d, want 1", reads)
	}
}

// Host-visible refusal codes stay stopped across reading calls; outside-dependent
// and undeclared (unknown) refusal codes pass again after another call in between.
func TestRefusalBasisDividesInterveningCalls(t *testing.T) {
	for _, tc := range []struct {
		name          string
		code          string
		wantAfterRead bool
		wantAfterUnch bool
	}{
		{name: "host-visible rule refusal", code: "SANDBOX_TRY_WRITE_ROOT", wantAfterRead: false, wantAfterUnch: false},
		{name: "outside-dependent refusal", code: "CAPTURE_URL_UNREACHABLE", wantAfterRead: true, wantAfterUnch: true},
		{name: "undeclared code defaults to unknown", code: "UNDECLARED_CUSTOM_CODE", wantAfterRead: true, wantAfterUnch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, between := range []struct {
				label string
				run   func(g *MemoryDoomLoopGuard, resp string)
				want  bool
			}{
				{
					label: "read tool",
					run: func(g *MemoryDoomLoopGuard, resp string) {
						testutil.FailErr(t, "read", g.RecordAttempt(t.Context(), "s", resp, "terminal_read", nil, nil, false))
					},
					want: tc.wantAfterRead,
				},
				{
					label: "unchanged command",
					run: func(g *MemoryDoomLoopGuard, resp string) {
						testutil.FailErr(t, "unchanged", g.RecordUnchanged(t.Context(), "s", resp, "command", map[string]any{"command": "ls"}))
					},
					want: tc.wantAfterUnch,
				},
			} {
				t.Run(between.label, func(t *testing.T) {
					g := NewMemoryDoomLoopGuard()
					args := map[string]any{"command": "retry-me"}
					for i := range DoomLoopMaxSameCodeRejects {
						testutil.FailErr(t, "refusal", g.RecordAttempt(t.Context(), "s", fmt.Sprintf("r-%d", i), "command", args, &api.InvocationFailure{Code: tc.code}, false))
					}
					allowed, _, _, err := g.Check(t.Context(), "s", "check-before", "command", args, true, nil)
					testutil.FailErr(t, "check before", err)
					if allowed {
						t.Fatal("back-to-back repeated refusal was not stopped")
					}
					between.run(g, "between")
					allowed, _, _, err = g.Check(t.Context(), "s", "check-after", "command", args, true, nil)
					testutil.FailErr(t, "check after", err)
					if allowed != between.want {
						t.Fatalf("allowed after %s = %t, want %t", between.label, allowed, between.want)
					}
				})
			}
		})
	}
}

// Asking again for a result is no answer to a refusal and no repetition either, when
// other commands ran between.
func TestACommandThatChangedNothingRenewsResultsOnly(t *testing.T) {
	g := NewMemoryDoomLoopGuard()
	status, log := map[string]any{"command": "git status"}, map[string]any{"command": "tail log"}
	for i := range DoomLoopMaxAttempts + 2 {
		for _, args := range []map[string]any{status, log} {
			allowed, count, _, err := g.Check(t.Context(), "s", fmt.Sprint(i), "command", args, true, nil)
			testutil.FailErr(t, "check", err)
			if !allowed || count != 0 {
				t.Fatalf("round %d: %v counted %d times, allowed=%t", i, args, count, allowed)
			}
			testutil.FailErr(t, "record", g.RecordUnchanged(t.Context(), "s", fmt.Sprintf("%d-%v", i, args), "command", args))
		}
	}
}
