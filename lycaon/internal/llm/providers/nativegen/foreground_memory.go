package nativegen

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/modelstore"
)

// acquireGeneration waits for transient memory pressure without holding the
// runtime gate, so a person can cancel the turn or change the selection.
func (p *Runtime) acquireGeneration(ctx context.Context, model string, render renderRequest, maximum int, priority inference.Priority, timing *attemptTiming, begin func(context.Context, measuredResult) (*progressCursor, error)) (context.Context, func(), *progressCursor, error) {
	var prepared *preparedPrompt
	var deadline time.Time
	for {
		work, release, err := p.acquireRequest(ctx, priority)
		if err != nil {
			return nil, nil, nil, err
		}
		if timing != nil {
			timing.acquired = time.Now()
		}
		if prepared == nil {
			prepared, err = p.preflight(work, model, render)
		} else {
			var current modelstore.Selection
			current, err = p.config.ModelStore.Selection()
			if err == nil && !sameSelection(current, prepared.selection) {
				err = ErrSelectionChanged
			}
		}
		if err != nil {
			release()
			return nil, nil, nil, err
		}
		minimum := prepared.measurement.InputTokens + maximum
		if maximum <= 0 || minimum > p.config.ContextLimit {
			release()
			return nil, nil, nil, fmt.Errorf("%w: need %d tokens, supported window %d", ErrContextCapacityExceeded, minimum, p.config.ContextLimit)
		}
		var warning *warningEnvelope
		if priority == inference.Foreground {
			warning = p.warningFor(prepared.artifact, minimum)
		}
		err = p.ensureWindow(work, model, "", minimum, prepared.artifact, warning)
		var capacity *liveLoadError
		if err == nil {
			if timing != nil {
				timing.loaded = time.Now()
			}
			prepared.generation = p.generation
			p.prepared = prepared
			var cursor *progressCursor
			cursor, err = begin(work, prepared.measurement)
			if err == nil {
				return work, release, cursor, nil
			}
			if priority == inference.Foreground && errors.As(err, &capacity) {
				// The under-permit guard rejected begin before sending it to the child.
				smaller, _ := p.loadWindow(minimum, nil, false)
				resize := p.ContextWindow() > smaller
				p.unload(work)
				if resize {
					release()
					continue
				}
			}
		}
		probeFailed := errors.Is(err, ErrMemoryProbe)
		if p.config.Backend != "mlx" || priority != inference.Foreground || (!errors.As(err, &capacity) && !probeFailed) {
			release()
			return nil, nil, nil, err
		}
		if probeFailed {
			capacity = &liveLoadError{}
		}
		state := p.publishWaitingForMemory(err)
		release()
		if deadline.IsZero() {
			deadline = time.Now().Add(foregroundMemoryWait)
		}
		if err := p.waitForLiveMemory(ctx, prepared.selection, capacity, deadline, warning); err != nil {
			if errors.Is(err, ErrMemoryPressureTimeout) {
				p.readiness.CompareAndSwap(state, &Readiness{State: "insufficient_memory", Action: "retry", Detail: err.Error()})
			} else if errors.Is(err, ErrMemoryProbe) {
				p.readiness.CompareAndSwap(state, &Readiness{State: "unavailable", Action: "retry", Detail: err.Error()})
			} else {
				p.readiness.CompareAndSwap(state, &Readiness{State: "idle", Action: "retry", Detail: err.Error()})
			}
			return nil, nil, nil, err
		}
	}
}

const foregroundMemoryWait = 2 * time.Minute

var ErrMemoryPressureTimeout = errors.New("native generation: memory is still busy; retry the request")
var ErrSelectionChanged = errors.New("native generation: model selection changed while waiting for memory")
var ErrMemoryProbe = errors.New("native generation: macOS memory headroom is unavailable")

func (p *Runtime) waitForLiveMemory(ctx context.Context, selection modelstore.Selection, capacity *liveLoadError, deadline time.Time, warning *warningEnvelope) error {
	ticks := time.NewTicker(time.Second)
	defer ticks.Stop()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	var probeFailures int
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.lifetime.Done():
			return p.lifetime.Err()
		case <-timer.C:
			return ErrMemoryPressureTimeout
		case <-ticks.C:
			current, err := p.config.ModelStore.Selection()
			if err != nil {
				return err
			}
			if !sameSelection(current, selection) {
				return ErrSelectionChanged
			}
			available, _, err := p.loadBudget(warning, 0)
			if errors.Is(err, ErrMemoryProbe) {
				probeFailures++
				if probeFailures >= 3 {
					return err
				}
				continue
			}
			probeFailures = 0
			if err == nil && p.memoryAvailable(capacity, available) {
				return nil
			}
		}
	}
}

func (p *Runtime) memoryAvailable(need *liveLoadError, live uint64) bool {
	host, device := p.config.HostMemory.Snapshot(), p.config.DeviceMemory.Snapshot()
	return live >= need.required && need.host <= host.CapacityBytes-host.ReservedBytes &&
		need.device <= device.CapacityBytes-device.ReservedBytes
}
