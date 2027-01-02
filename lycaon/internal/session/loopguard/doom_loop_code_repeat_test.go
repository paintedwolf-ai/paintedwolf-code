package loopguard

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/limits"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// One tool rejected under one Code while the args keep changing: the arc the
// identical-args counters cannot see, since every rewording lands in a new bucket.
func TestPerCodeTotalSurvivesRewording(t *testing.T) {
	t.Parallel()
	g := NewMemoryDoomLoopGuard()
	ctx := context.Background()
	const sess = "s1"

	reworded := []string{
		`list | grep -E "^.*name@"`,
		`list | grep -E "name@1.2.3"`,
		`list | grep "name@1.2.3"`,
	}
	for i, command := range reworded {
		args := map[string]any{"command": command}
		testutil.FailErr(t, "RecordAttempt", g.RecordAttempt(ctx, sess, uuid.NewString(), "command", args, &api.InvocationFailure{Code: "COMMAND_NOT_ARGV"}, false))
		if got := g.CodeRejectResponses(sess, "command", "COMMAND_NOT_ARGV"); got != i+1 {
			t.Fatalf("after %d rejections total=%d — rewording the args must not reset the Code's count", i+1, got)
		}
	}

	if got := g.CodeRejectResponses(sess, "command", "COMMAND_NOT_ARGV"); got < DoomLoopMaxCodeRepeats {
		t.Fatalf("total=%d never reaches the escalation threshold %d", got, DoomLoopMaxCodeRepeats)
	}

	// The identical-args counter sees three buckets of one on the same arc.
	for _, command := range reworded {
		allowed, count, repeatedCode, err := g.Check(ctx, sess, uuid.NewString(), "command", map[string]any{"command": command}, false, nil)
		testutil.FailErr(t, "Check", err)
		if !allowed || repeatedCode != "" {
			t.Fatalf("identical-args guard blocked a reworded call (count=%d code=%q)", count, repeatedCode)
		}
	}
}

// A loop is repetition with no success in between, whatever arguments the success had:
// a repaired call is usually a reworded one.
func TestASuccessInBetweenEndsTheRun(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		tool, response string
		want           int
	}{
		"the tool succeeded":                                   {"command", "between", 1},
		"the tool under another casing":                        {"Command", "between", 1},
		"another tool succeeded":                               {"edit", "between", 3},
		"a success of the same response as the last rejection": {"command", "second", 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := NewMemoryDoomLoopGuard()
			reject := func(response string) {
				testutil.FailErr(t, "record rejection", g.RecordAttempt(t.Context(), "s", response, "command", map[string]any{"command": response}, &api.InvocationFailure{Code: "WAIT_HIDDEN_TEXT"}, false))
			}
			reject("first")
			reject("second")
			testutil.FailErr(t, "record success", g.RecordAttempt(t.Context(), "s", tc.response, tc.tool, map[string]any{"command": "repaired"}, nil, false))
			reject("third")
			if got := g.CodeRejectResponses("s", "command", "WAIT_HIDDEN_TEXT"); got != tc.want {
				t.Fatalf("count = %d, want %d", got, tc.want)
			}
		})
	}
}

// Counting is per (tool, Code), so an unrelated rule's rejection does not accrue.
func TestPerCodeTotalIsScopedToToolAndCode(t *testing.T) {
	t.Parallel()
	g := NewMemoryDoomLoopGuard()
	ctx := context.Background()
	const sess = "s1"
	args := map[string]any{"command": "x"}

	testutil.FailErr(t, "RecordAttempt pipeline", g.RecordAttempt(ctx, sess, uuid.NewString(), "command", args, &api.InvocationFailure{Code: "COMMAND_NOT_ARGV"}, false))
	testutil.FailErr(t, "RecordAttempt missing command", g.RecordAttempt(ctx, sess, uuid.NewString(), "command", args, &api.InvocationFailure{Code: "COMMAND_NOT_FOUND"}, false))
	testutil.FailErr(t, "RecordAttempt verify", g.RecordAttempt(ctx, sess, uuid.NewString(), "verify", args, &api.InvocationFailure{Code: "COMMAND_NOT_ARGV"}, false))

	for _, tc := range []struct {
		tool, code string
		want       int
	}{
		{"command", "COMMAND_NOT_ARGV", 1},
		{"command", "COMMAND_NOT_FOUND", 1},
		{"verify", "COMMAND_NOT_ARGV", 1},
		{"command", "GREP_REGEX_INVALID", 0},
	} {
		if got := g.CodeRejectResponses(sess, tc.tool, tc.code); got != tc.want {
			t.Errorf("CodeRejectResponses(%s, %s)=%d want %d", tc.tool, tc.code, got, tc.want)
		}
	}
}

// Sessions do not pool rejections, and a rejection with no Code accrues nowhere.
func TestPerCodeTotalIsPerSessionAndIgnoresCodelessRejections(t *testing.T) {
	t.Parallel()
	g := NewMemoryDoomLoopGuard()
	ctx := context.Background()
	args := map[string]any{"command": "x"}

	testutil.FailErr(t, "RecordAttempt coded", g.RecordAttempt(ctx, "s1", uuid.NewString(), "command", args, &api.InvocationFailure{Code: "COMMAND_NOT_ARGV"}, false))
	testutil.FailErr(t, "RecordAttempt codeless", g.RecordAttempt(ctx, "s1", uuid.NewString(), "command", args, &api.InvocationFailure{}, false))

	if got := g.CodeRejectResponses("s1", "command", "COMMAND_NOT_ARGV"); got != 1 {
		t.Errorf("s1 total=%d want 1 — a codeless rejection must not accrue to a Code", got)
	}
	if got := g.CodeRejectResponses("s2", "command", "COMMAND_NOT_ARGV"); got != 0 {
		t.Errorf("s2 total=%d want 0 — one session's rejections are not another's", got)
	}
}

func TestCodeRejectSameResponseSuccessTracksMixedResponse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fail := &api.InvocationFailure{Code: "COMMAND_NOT_ARGV"}

	t.Run("pure rejections have no same-response success", func(t *testing.T) {
		g := NewMemoryDoomLoopGuard()
		for _, resp := range []string{"r1", "r2", "r3"} {
			testutil.FailErr(t, resp, g.RecordAttempt(ctx, "s", resp, "command", map[string]any{"command": resp}, fail, false))
		}
		if g.CodeRejectResponses("s", "command", "COMMAND_NOT_ARGV") != 3 {
			t.Fatal("expected 3 rejected responses")
		}
		if g.CodeRejectSameResponseSuccess("s", "command", "COMMAND_NOT_ARGV") {
			t.Fatal("pure rejections must report sameResponseSuccess=false")
		}
	})

	t.Run("reject then success in response 1 then two rejections", func(t *testing.T) {
		g := NewMemoryDoomLoopGuard()
		testutil.FailErr(t, "r1 reject", g.RecordAttempt(ctx, "s", "r1", "command", map[string]any{"command": "bad"}, fail, false))
		testutil.FailErr(t, "r1 success", g.RecordAttempt(ctx, "s", "r1", "command", map[string]any{"command": "ok"}, nil, false))
		testutil.FailErr(t, "r2 reject", g.RecordAttempt(ctx, "s", "r2", "command", map[string]any{"command": "bad2"}, fail, false))
		testutil.FailErr(t, "r3 reject", g.RecordAttempt(ctx, "s", "r3", "command", map[string]any{"command": "bad3"}, fail, false))
		if g.CodeRejectResponses("s", "command", "COMMAND_NOT_ARGV") != 3 {
			t.Fatal("expected 3 counted responses")
		}
		if !g.CodeRejectSameResponseSuccess("s", "command", "COMMAND_NOT_ARGV") {
			t.Fatal("mixed response must report sameResponseSuccess=true")
		}
	})

	t.Run("success then reject in response 1 then two rejections", func(t *testing.T) {
		g := NewMemoryDoomLoopGuard()
		testutil.FailErr(t, "r1 success", g.RecordAttempt(ctx, "s", "r1", "command", map[string]any{"command": "ok"}, nil, false))
		testutil.FailErr(t, "r1 reject", g.RecordAttempt(ctx, "s", "r1", "command", map[string]any{"command": "bad"}, fail, false))
		testutil.FailErr(t, "r2 reject", g.RecordAttempt(ctx, "s", "r2", "command", map[string]any{"command": "bad2"}, fail, false))
		testutil.FailErr(t, "r3 reject", g.RecordAttempt(ctx, "s", "r3", "command", map[string]any{"command": "bad3"}, fail, false))
		if g.CodeRejectResponses("s", "command", "COMMAND_NOT_ARGV") != 3 {
			t.Fatal("expected 3 counted responses")
		}
		if !g.CodeRejectSameResponseSuccess("s", "command", "COMMAND_NOT_ARGV") {
			t.Fatal("success-then-reject response must report sameResponseSuccess=true")
		}
	})
}

// AC-MID-09: visibility repair ends in a wait this guard must also admit. An
// identical wait refused up to the repair bound still passes, or the coordinator
// would trade one refusal loop for another.
func TestExhaustedVisibilityRepairAdmitsTheIdenticalWait(t *testing.T) {
	t.Parallel()
	g := NewMemoryDoomLoopGuard()
	ctx := context.Background()
	args := map[string]any{"timeout_ms": 60000}
	for range limits.DefaultWaitVisibilityRepairs {
		testutil.FailErr(t, "RecordAttempt", g.RecordAttempt(ctx, "s1", uuid.NewString(), "wait", args, &api.InvocationFailure{Code: policycode.WaitHiddenText.String()}, false))
	}
	allowed, _, _, err := g.Check(ctx, "s1", uuid.NewString(), "wait", args, true, nil)
	testutil.FailErr(t, "Check", err)
	if !allowed {
		t.Fatalf("%d visibility refusals made the doom-loop guard refuse the permitted wait", limits.DefaultWaitVisibilityRepairs)
	}
}
