package pythonruntime

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
)

// A guest call that reaches the host after the run's context ended stops the
// run as cancelled, never as a refused effect.
func TestNativeHostCallAfterContextEndsLatchesCancellation(t *testing.T) {
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancelExpired()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	spent, end := context.WithCancelCause(context.Background())
	end(context.DeadlineExceeded)
	for name, tc := range map[string]struct {
		ctx    context.Context
		reason string
	}{
		"deadline": {ctx: expired, reason: "execution timed out"},
		"run time": {ctx: spent, reason: "execution timed out"},
		"canceled": {ctx: canceled, reason: "execution canceled"},
	} {
		t.Run(name, func(t *testing.T) {
			latch := NewStopLatch(nil)
			host := newNativeWASIHost(tc.ctx, nil, nil, nil, nil, nil, nil, nil, latch, nil, nil)
			if action, _ := host.dispatch(nil, wasiOpClockTimeGet, nil); action != wasiActionHostStop {
				t.Fatalf("action = %d, want a host stop", action)
			}
			stop := latch.Stop()
			if stop == nil || stop.Code != policycode.PythonCancelled || stop.Reason != tc.reason {
				t.Fatalf("stop = %+v, want %s (%s)", stop, policycode.PythonCancelled, tc.reason)
			}
		})
	}
}
