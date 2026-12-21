package projectpaths

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestDatabaseRetentionAdmission(t *testing.T) {
	m, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 64, State: 64})
	testutil.FailErr(t, "toolcontract.NewProgramMemory failed", err)
	b := DatabaseBudget{Memory: m}
	release, err := b.Reserve(t.Context(), "first", 64)
	testutil.FailErr(t, "b.Reserve failed", err)
	_, err = b.Reserve(t.Context(), "second", 1)
	var limit *toolcontract.ProgramMemoryLimitError
	if !errors.Is(err, graph.ErrLimit) || !errors.As(err, &limit) || limit.Held != 64 {
		t.Fatal("unrecoverable eviction signal", err)
	}
	release()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = b.Reserve(ctx, "third", 32)
	if !errors.Is(err, context.Canceled) || errors.Is(err, graph.ErrLimit) || m.InUse().Working != 0 {
		t.Fatal("cancellation created memory pressure", err, m.InUse())
	}
}
