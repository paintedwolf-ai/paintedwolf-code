//go:build !paintedwolf_release

package pythonruntime

import (
	"context"

	"github.com/lycaon/lycaon/internal/policycode"
)

// The lease covers preparation, guest execution and workspace settlement.
func (r *WazeroRuntime) admit() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == nil {
		return false
	}
	r.drain.Add(1)
	return true
}

func (r *WazeroRuntime) register(latch *StopLatch) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == nil {
		return false
	}
	r.active[latch] = struct{}{}
	return true
}

func (r *WazeroRuntime) unregister(latch *StopLatch) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.active, latch)
}

// Close interrupts guests once. Each caller may stop waiting independently.
func (r *WazeroRuntime) Close(ctx context.Context) error {
	r.mu.Lock()
	if r.active != nil {
		active := r.active
		r.active = nil
		close(r.closing)
		if r.compileCancel != nil {
			r.compileCancel()
		}
		go r.finishClose(context.WithoutCancel(ctx), active)
	}
	r.mu.Unlock()
	select {
	case <-r.closeDone:
		return r.closeErr
	default:
	}
	select {
	case <-r.closeDone:
		return r.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *WazeroRuntime) finishClose(ctx context.Context, active map[*StopLatch]struct{}) {
	for latch := range active {
		latch.Trigger(TerminalStop{Code: policycode.PythonCancelled, Reason: "runtime closed"})
	}
	r.drain.Wait()
	r.closeErr = r.rt.Close(ctx)
	r.compiled = nil
	r.compiledMetered = nil
	r.wasmBytes = nil
	close(r.closeDone)
}
