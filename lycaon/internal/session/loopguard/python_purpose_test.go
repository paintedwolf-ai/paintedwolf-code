package loopguard

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestPythonRepeatGuardIgnoresPurpose(t *testing.T) {
	t.Parallel()

	g := NewMemoryDoomLoopGuard()
	ctx := context.Background()

	argsA := map[string]any{"code": "print(1)", "purpose": "First wording"}
	argsB := map[string]any{"code": "print(1)", "purpose": "Second wording"}
	argsBlank := map[string]any{"code": "print(1)"}
	argsOther := map[string]any{"code": "print(2)", "purpose": "First wording"}

	if err := g.RecordAttempt(ctx, "s1", "resp-1", "python", argsA, nil, false); err != nil {
		t.Fatalf("record attempt 1: %v", err)
	}
	if err := g.RecordAttempt(ctx, "s1", "resp-2", "python", argsB, nil, false); err != nil {
		t.Fatalf("record attempt 2: %v", err)
	}
	if err := g.RecordAttempt(ctx, "s1", "resp-3", "python", argsBlank, nil, false); err != nil {
		t.Fatalf("record attempt 3: %v", err)
	}
	allowed, count, _, err := g.Check(ctx, "s1", "resp-4", "python", argsA, true, nil)
	if err != nil {
		t.Fatalf("Check(argsA): %v", err)
	}
	if !allowed || count != 3 {
		t.Fatalf("Check with reworded purpose = (allowed=%v, count=%d), want (true, 3)", allowed, count)
	}
	_, otherCount, _, err := g.Check(ctx, "s1", "resp-4", "python", argsOther, true, nil)
	if err != nil {
		t.Fatalf("Check(argsOther): %v", err)
	}
	if otherCount != 0 {
		t.Fatalf("Check for different code = %d, want 0", otherCount)
	}
}

func TestPythonSuccessfulRetryWithDifferentPurposeClearsFailureStreak(t *testing.T) {
	t.Parallel()

	g := NewMemoryDoomLoopGuard()
	ctx := context.Background()

	argsA := map[string]any{"code": "print(1)", "purpose": "Attempt under purpose A"}
	argsB := map[string]any{"code": "print(1)", "purpose": "Retry under purpose B"}
	fail := &api.InvocationFailure{Code: "PYTHON_WORK_LIMIT_EXCEEDED"}

	if err := g.RecordAttempt(ctx, "s-retry", "resp-1", "python", argsA, fail, false); err != nil {
		t.Fatalf("record failure 1: %v", err)
	}
	if err := g.RecordAttempt(ctx, "s-retry", "resp-2", "python", argsA, fail, false); err != nil {
		t.Fatalf("record failure 2: %v", err)
	}
	allowed, _, repeatedCode, err := g.Check(ctx, "s-retry", "resp-3", "python", argsB, true, nil)
	if err != nil {
		t.Fatalf("Check before retry: %v", err)
	}
	if allowed || repeatedCode != fail.Code {
		t.Fatalf("Check before retry = (allowed=%v, code=%q), want (false, %q)", allowed, repeatedCode, fail.Code)
	}

	// Successful retry of the same code with a different purpose clears the earlier failure streak.
	if err := g.RecordAttempt(ctx, "s-retry", "resp-3", "python", argsB, nil, false); err != nil {
		t.Fatalf("record successful retry: %v", err)
	}
	allowedAfter, _, codeAfter, err := g.Check(ctx, "s-retry", "resp-4", "python", argsA, true, nil)
	if err != nil {
		t.Fatalf("Check after retry: %v", err)
	}
	if !allowedAfter || codeAfter != "" {
		t.Fatalf("Check after successful retry = (allowed=%v, code=%q), want (true, \"\")", allowedAfter, codeAfter)
	}
}
