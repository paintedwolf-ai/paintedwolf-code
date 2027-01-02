package loopguard

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A refusal is counted against the state it was given in. Another state or an
// unknown state starts the count again, and an unreadable state decides nothing.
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
		testutil.FailErr(t, "record refusal", g.RecordAttempt(t.Context(), "s", fmt.Sprint(responses), "command", args, &api.InvocationFailure{Code: "PATH_DENIED"}, false))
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
	failure = errors.New("unreadable")
	if got, _, _, err := g.Check(t.Context(), "s", "check", "command", args, true, nil); got || !errors.Is(err, failure) {
		t.Fatalf("unread state: allowed=%t err=%v", got, err)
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
