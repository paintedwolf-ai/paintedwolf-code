package portablepython

import (
	"context"
	"errors"
	"testing"
)

// A spent run time ends the program as timed out, not as canceled.
func TestSpentRunTimeEndsTheProgramAsTimedOut(t *testing.T) {
	ctx, end := context.WithCancelCause(t.Context())
	ctx = limitRunTime(ctx, 0, end)
	<-ctx.Done()
	if cause := context.Cause(ctx); !errors.Is(cause, context.DeadlineExceeded) {
		t.Fatalf("cause = %v, want the deadline", cause)
	}
}
