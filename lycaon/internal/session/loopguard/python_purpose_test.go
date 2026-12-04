package loopguard

import (
	"context"
	"testing"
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
