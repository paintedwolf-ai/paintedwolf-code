package nativegen

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/modelstore"
)

const memoryCheckInterval = 5 * time.Second

type parkedModel struct {
	selection modelstore.Selection
	admitted  bool
}

type deferredLoad struct {
	selection modelstore.Selection
	capacity  *liveLoadError
	repair    bool
}

func sameSelection(a, b modelstore.Selection) bool {
	return a.Model != "" && a.Model == b.Model && a.Device == b.Device && a.Revision == b.Revision
}

// WarmSelected handles an explicit load request for the installed revision.
func (p *Runtime) WarmSelected(ctx context.Context) error {
	ctx, release, err := p.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	if p.config.ModelStore == nil {
		return errors.New("native generation: model store is unavailable")
	}
	selection, err := p.config.ModelStore.Selection()
	if err != nil || selection.Model == "" {
		return err
	}
	return p.requestLoad(ctx, selection, false)
}

func (p *Runtime) requestLoad(ctx context.Context, selection modelstore.Selection, repair bool) error {
	// A refresh of a waiting request must not discard consent to retry a
	// previously interrupted revision.
	if pending := p.deferred; pending != nil && sameSelection(pending.selection, selection) {
		repair = repair || pending.repair
	}
	p.deferred = nil
	repairRevision := ""
	if repair {
		repairRevision = selection.Revision
	}
	err := p.ensureLoadedWithRecovery(ctx, selection.Model, repairRevision)
	var capacity *liveLoadError
	if p.config.Backend != "mlx" || ctx.Err() != nil || !errors.As(err, &capacity) {
		return err
	}
	p.deferred = &deferredLoad{selection: selection, capacity: capacity, repair: repair}
	p.publishWaitingForMemory(err)
	return nil
}

// CancelModelWork cancels an install or a load deferred for memory.
func (p *Runtime) CancelModelWork(ctx context.Context) error {
	if err := p.CancelTransfer(ctx); err != nil || p == nil || p.config.Backend != "mlx" {
		return err
	}
	_, release, err := p.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	if p.deferred == nil {
		return nil
	}
	selection := p.deferred.selection
	p.deferred = nil
	if p.parked == nil || !sameSelection(p.parked.selection, selection) {
		p.parked = &parkedModel{selection: selection}
	}
	interrupted, err := p.interruptedMLXRuntime(selection.Model)
	if err != nil {
		p.ReportSelectionError(err)
		return err
	}
	if interrupted {
		p.settleReadiness(modelstore.ErrInterruptedMLXRuntime)
	} else {
		p.publishReadiness("idle", "retry")
	}
	return nil
}

func (p *Runtime) publishWaitingForMemory(err error) *Readiness {
	state := &Readiness{State: "insufficient_memory", Action: "none", Detail: err.Error()}
	if errors.Is(err, ErrMemoryProbe) {
		state.State = "unavailable"
	}
	p.readiness.Store(state)
	return state
}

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

func (p *Runtime) maintainMemory(ctx context.Context) {
	ticks := time.NewTicker(memoryCheckInterval)
	defer ticks.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks.C:
			p.checkModelMemory(ctx)
		}
	}
}

func (p *Runtime) checkModelMemory(ctx context.Context) {
	ctx, release, acquired := p.acquirePreparation(ctx)
	if !acquired {
		return
	}
	defer release()
	if p.deferred != nil {
		p.resumeLoad(ctx)
		return
	}
	if p.loaded == nil || p.Readiness().State != "ready" {
		p.pressureSamples = 0
		return
	}
	sample := p.config.SystemMemory
	if sample == nil {
		sample = inference.ReadLiveMemory
	}
	memory, err := sample()
	if err != nil || memory.Pressure == inference.PressureNormal {
		p.pressureSamples = 0
		return
	}
	p.pressureSamples++
	if p.pressureSamples < 2 {
		return
	}
	lease := p.loaded.process.lease.Manifest
	p.parked = &parkedModel{
		selection: modelstore.Selection{Model: lease.Model, Device: lease.Device, Revision: lease.Revision},
		admitted:  true,
	}
	p.unload(ctx)
	p.pressureSamples = 0
	p.publishReadiness("idle", "retry")
}

func (p *Runtime) resumeLoad(ctx context.Context) {
	pending := p.deferred
	selection, err := p.config.ModelStore.Selection()
	if err != nil || !sameSelection(selection, pending.selection) {
		p.deferred = nil
		p.settleReadiness(err)
		return
	}
	available, err := p.liveLoadBudget()
	if err != nil || !p.memoryAvailable(pending.capacity, available) {
		return
	}
	if err := p.requestLoad(ctx, selection, pending.repair); errors.Is(err, context.Canceled) && p.lifetime.Err() == nil {
		// Foreground work can preempt the background attempt.
		p.deferred = pending
		p.publishWaitingForMemory(&liveLoadError{reason: "the model is waiting for memory"})
	}
}
