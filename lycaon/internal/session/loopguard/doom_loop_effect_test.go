package loopguard

import (
	"context"
	"github.com/lycaon/lycaon/pkg/api"
	"testing"

	"github.com/google/uuid"
)

func buildArgs() map[string]any {
	return map[string]any{"command": "go build -o bin .", "cwd": "reloader"}
}

func editArgs(path string) map[string]any {
	return map[string]any{"path": path, "old": "v1", "new": "v2"}
}

// The edit/build/run cycle issues byte-identical build args every time around,
// and each of those calls is correct.
func TestRebuildAfterEditIsNotARepeat(t *testing.T) {
	ctx := context.Background()
	g := NewMemoryDoomLoopGuard()

	for round := range 6 {
		if err := g.RecordAttempt(ctx, "sess", uuid.NewString(), "edit", editArgs("main.go"), nil, true); err != nil {
			t.Fatalf("round %d record edit: %v", round, err)
		}
		allowed, count, _, err := g.Check(ctx, "sess", uuid.NewString(), "command", buildArgs(), false, nil)
		if err != nil {
			t.Fatalf("round %d check build: %v", round, err)
		}
		if !allowed {
			t.Fatalf("round %d blocked a rebuild after an edit", round)
		}
		if count != 0 {
			t.Fatalf("round %d rebuild counted as repeat %d", round, count)
		}
		if err := g.RecordAttempt(ctx, "sess", uuid.NewString(), "command", buildArgs(), nil, true); err != nil {
			t.Fatalf("round %d record build: %v", round, err)
		}
	}
}

// Two effectful calls alternating are the shape of a real dev loop: build, then
// restart what was built. Neither is a repeat of itself.
func TestBuildAndRestartAlternatingAreNotRepeats(t *testing.T) {
	ctx := context.Background()
	g := NewMemoryDoomLoopGuard()
	run := map[string]any{"command": "./bin ./sample", "background": true}

	for round := range 6 {
		for _, step := range []struct {
			tool string
			args map[string]any
		}{{"command", buildArgs()}, {"command", run}} {
			allowed, count, code, err := g.Check(ctx, "sess", uuid.NewString(), step.tool, step.args, false, nil)
			if err != nil {
				t.Fatalf("round %d check: %v", round, err)
			}
			if !allowed || count != 0 || code != "" {
				t.Fatalf("round %d %v = (allowed=%v count=%d code=%q), want (true, 0, \"\")", round, step.args["command"], allowed, count, code)
			}
			if err := g.RecordAttempt(ctx, "sess", uuid.NewString(), step.tool, step.args, nil, true); err != nil {
				t.Fatalf("round %d record: %v", round, err)
			}
		}
	}
}

// An invocation repeated with nothing in between still reaches the block.
func TestUninterruptedRepeatStillBlocks(t *testing.T) {
	ctx := context.Background()
	g := NewMemoryDoomLoopGuard()

	for i := range DoomLoopMaxAttempts {
		allowed, count, _, err := g.Check(ctx, "sess", uuid.NewString(), "command", buildArgs(), false, nil)
		if err != nil {
			t.Fatalf("attempt %d check: %v", i, err)
		}
		if !allowed {
			t.Fatalf("attempt %d blocked before the cap at %d", i, DoomLoopMaxAttempts)
		}
		if count != i {
			t.Fatalf("attempt %d counted %d", i, count)
		}
		if err := g.RecordAttempt(ctx, "sess", uuid.NewString(), "command", buildArgs(), nil, true); err != nil {
			t.Fatalf("attempt %d record: %v", i, err)
		}
	}
	allowed, count, _, err := g.Check(ctx, "sess", uuid.NewString(), "command", buildArgs(), false, nil)
	if err != nil {
		t.Fatalf("cap check error: %v", err)
	}
	if allowed || count != DoomLoopMaxAttempts {
		t.Fatalf("identical call at cap = (allowed=%v count=%d), want (false, %d)", allowed, count, DoomLoopMaxAttempts)
	}
}

// Surveying between two identical mutations is not progress, so reads leave the
// count intact.
func TestReadOnlyCallsDoNotClearTheCount(t *testing.T) {
	ctx := context.Background()
	g := NewMemoryDoomLoopGuard()
	write := map[string]any{"path": "main.go", "content": "package main"}

	for i := range DoomLoopMaxAttempts {
		if err := g.RecordAttempt(ctx, "sess", uuid.NewString(), "write", write, nil, true); err != nil {
			t.Fatalf("attempt %d record write: %v", i, err)
		}
		if err := g.RecordAttempt(ctx, "sess", uuid.NewString(), "read", map[string]any{"path": "other.go"}, nil, false); err != nil {
			t.Fatalf("attempt %d record read: %v", i, err)
		}
	}
	allowed, count, _, err := g.Check(ctx, "sess", uuid.NewString(), "write", write, false, nil)
	if err != nil {
		t.Fatalf("read-only check error: %v", err)
	}
	if allowed || count != DoomLoopMaxAttempts {
		t.Fatalf("repeated write after reads = (allowed=%v count=%d), want (false, %d)", allowed, count, DoomLoopMaxAttempts)
	}
}

// A rejected call changed nothing, so it cannot clear another bucket's history;
// otherwise a failing tool launders every repeat beside it.
func TestRejectedCallsDoNotClearAnotherBucket(t *testing.T) {
	ctx := context.Background()
	g := NewMemoryDoomLoopGuard()

	for i := range DoomLoopMaxAttempts {
		if err := g.RecordAttempt(ctx, "sess", uuid.NewString(), "command", buildArgs(), nil, true); err != nil {
			t.Fatalf("attempt %d record build: %v", i, err)
		}
		if err := g.RecordAttempt(ctx, "sess", uuid.NewString(), "edit", editArgs("missing.go"), &api.InvocationFailure{Code: "EDIT_NO_MATCH"}, false); err != nil {
			t.Fatalf("attempt %d record failed edit: %v", i, err)
		}
	}
	allowed, count, _, err := g.Check(ctx, "sess", uuid.NewString(), "command", buildArgs(), false, nil)
	if err != nil {
		t.Fatalf("rejected-bucket check error: %v", err)
	}
	if allowed || count != DoomLoopMaxAttempts {
		t.Fatalf("repeated build after failing edits = (allowed=%v count=%d), want (false, %d)", allowed, count, DoomLoopMaxAttempts)
	}
}

// Rejects under one Code stop when the inputs move: the fix is often the same
// call after a real change.
func TestSameCodeRunResetsAfterAnInterveningEffect(t *testing.T) {
	ctx := context.Background()
	g := NewMemoryDoomLoopGuard()
	call := map[string]any{"command": "go test ./...", "cwd": "."}

	for i := range DoomLoopMaxSameCodeRejects {
		if err := g.RecordAttempt(ctx, "sess", uuid.NewString(), "command", call, &api.InvocationFailure{Code: "SANDBOX_TRY_WRITE_ROOT"}, false); err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	allowed, count, code, err := g.Check(ctx, "sess", uuid.NewString(), "command", call, false, nil)
	if err != nil {
		t.Fatalf("same-code block check error: %v", err)
	}
	if allowed || count != DoomLoopMaxSameCodeRejects || code != "SANDBOX_TRY_WRITE_ROOT" {
		t.Fatalf("same-Code run = (allowed=%v count=%d code=%q), want (false, %d, SANDBOX_TRY_WRITE_ROOT)", allowed, count, code, DoomLoopMaxSameCodeRejects)
	}
	if err := g.RecordAttempt(ctx, "sess", uuid.NewString(), "write", map[string]any{"path": "go.mod"}, nil, true); err != nil {
		t.Fatalf("record intervening write: %v", err)
	}
	allowed, count, code, err = g.Check(ctx, "sess", uuid.NewString(), "command", call, false, nil)
	if err != nil {
		t.Fatalf("reset check error: %v", err)
	}
	if !allowed || count != 0 || code != "" {
		t.Fatalf("after inputs moved = (allowed=%v count=%d code=%q), want (true, 0, \"\")", allowed, count, code)
	}
}
