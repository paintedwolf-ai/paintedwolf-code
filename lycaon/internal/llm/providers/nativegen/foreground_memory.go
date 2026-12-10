package nativegen

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/modelstore"
	"github.com/lycaon/lycaon/internal/workcount"
)

type windowAttempt uint8

const (
	initialWindow windowAttempt = iota
	qualifiedReload
	exactReload
)

type requestAdmission struct {
	requiredArtifact string
	agentTools       bool
	windowAttempt    windowAttempt
	resampledBegin   bool
	maximum          int
	lastWait         string
	selection        modelstore.Selection
	prepared         *preparedPrompt
	deadline         time.Time
}

// acquireGeneration waits for transient memory pressure without holding the
// runtime gate, so a person can cancel the turn or change the selection.
func (p *Runtime) acquireGeneration(ctx context.Context, model string, render renderRequest, priority inference.Priority, timing *attemptTiming, a *requestAdmission, begin func(context.Context, measuredResult) (*progressCursor, error)) (context.Context, func(), *progressCursor, error) {
	for {
		work, release, err := a.acquirePrompt(ctx, p, model, render, priority, timing)
		if err != nil {
			return nil, nil, nil, err
		}
		// The foreground now owns the runtime gate.
		modelcall.ReleaseResidentPreparation(ctx)
		if timing != nil {
			timing.measured = time.Now()
		}
		prepared := a.prepared
		if a.requiredArtifact != "" && a.requiredArtifact != prepared.artifact {
			release()
			return nil, nil, nil, ErrSelectionChanged
		}
		a.maximum = modelcall.CapOutputTokens(a.maximum, attemptCeiling(prepared.artifact, a.agentTools), 0)
		minimum := prepared.measurement.InputTokens + a.maximum
		if a.maximum <= 0 || minimum > p.config.ContextLimit {
			release()
			return nil, nil, nil, fmt.Errorf("%w: need %d tokens, supported window %d", ErrContextCapacityExceeded, minimum, p.config.ContextLimit)
		}
		request := windowRequest{minimum: minimum}
		var reuse, warning *memoryEnvelope
		if priority == inference.Foreground {
			reuse, warning = p.envelopesFor(prepared.artifact, minimum)
			if reuse != nil && a.windowAttempt != exactReload {
				request.reuseLimit = reuse.MaxContext
			}
		}
		phase := "cold_load"
		err = p.ensureWindow(work, model, "", request, prepared.artifact, warning)
		var capacity *liveLoadError
		if err == nil {
			if timing != nil {
				timing.loaded = time.Now()
			}
			prepared.generation = p.generation
			p.prepared = prepared
			var cursor *progressCursor
			phase = "begin"
			cursor, err = begin(work, prepared.measurement)
			if err == nil {
				if priority == inference.Foreground {
					// A real foreground turn separates idle pressure observations.
					p.pressureSamples = 0
				}
				cursor.artifact = prepared.artifact
				return work, release, cursor, nil
			}
			if priority == inference.Foreground && errors.As(err, &capacity) {
				if !a.resampledBegin && capacity.warningWithHeadroom() {
					// Loading the weights can cause a short warning even when the
					// remaining bytes fit. Keep them resident for one sample without
					// submitting GPU work or holding the dispatch gate.
					a.resampledBegin = true
					if err := a.pauseAfterLoad(ctx, p, release, capacity, warning); err != nil {
						return nil, nil, nil, err
					}
					continue
				}
				// The under-permit guard rejected begin before sending it to the child.
				smaller, _ := p.loadWindow(minimum, nil, false)
				residentWindow := p.ContextWindow()
				p.unload(work)
				if residentWindow > smaller {
					// An oversized resident can lose warning eligibility while its weights
					// still fit. Inspect the qualified reuse band on its first reload.
					a.windowAttempt = a.nextWindowAttempt(request, smaller, residentWindow, warning, capacity)
					release()
					continue
				}
			}
		}
		if request.reuseLimit > 0 && errors.As(err, &capacity) && capacity.window > (minimum+255)/256*256 {
			// OS headroom or app reservations can change after inspection.
			// Retry the exact minimum without waiting for optional cache space.
			a.windowAttempt = exactReload
			release()
			continue
		}
		probeFailed := errors.Is(err, ErrMemoryProbe)
		if p.config.Backend != "mlx" || priority != inference.Foreground || (!errors.As(err, &capacity) && !probeFailed) {
			release()
			return nil, nil, nil, err
		}
		if probeFailed {
			capacity = &liveLoadError{phase: phase}
		}
		if err := a.wait(ctx, p, release, err, capacity, warning); err != nil {
			return nil, nil, nil, err
		}
	}
}

func (a *requestAdmission) nextWindowAttempt(request windowRequest, minimum, resident int, warning *memoryEnvelope, capacity *liveLoadError) windowAttempt {
	if a.windowAttempt == initialWindow && request.reuseLimit > minimum && warning != nil && resident > warning.MaxContext && capacity.warningWithHeadroom() {
		return qualifiedReload
	}
	return exactReload
}

func (e *liveLoadError) warningWithHeadroom() bool {
	return e.pressure == "warning" && e.available != nil && *e.available >= e.required
}

func (a *requestAdmission) pauseAfterLoad(ctx context.Context, p *Runtime, release func(), capacity *liveLoadError, warning *memoryEnvelope) error {
	a.logWait(ctx, p, capacity, capacity, warning)
	prior := p.readiness.Load()
	waiting := p.publishWaitingForMemory(capacity)
	release()
	defer p.readiness.CompareAndSwap(waiting, prior)
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.lifetime.Done():
		return p.lifetime.Err()
	case <-timer.C:
		return nil
	}
}

func (a *requestAdmission) wait(ctx context.Context, p *Runtime, release func(), reason error, capacity *liveLoadError, warning *memoryEnvelope) error {
	modelcall.ReleaseResidentPreparation(ctx)
	a.logWait(ctx, p, capacity, reason, warning)
	prior := p.readiness.Load()
	waiting := p.publishWaitingForMemory(reason)
	release()
	if a.deadline.IsZero() {
		a.deadline = time.Now().Add(foregroundMemoryWait)
	}
	err := p.waitForLiveMemory(ctx, a.selection, capacity, a.deadline, warning)
	if err == nil {
		p.readiness.CompareAndSwap(waiting, prior)
	} else {
		state := ReadinessState("idle")
		switch {
		case errors.Is(err, ErrMemoryPressureTimeout):
			err = fmt.Errorf("%w (%s)", err, reason.Error())
			state = "insufficient_memory"
		case errors.Is(err, ErrMemoryProbe):
			state = "unavailable"
		}
		p.readiness.CompareAndSwap(waiting, &Readiness{State: state, Action: "retry", Detail: err.Error()})
	}
	return err
}

const foregroundMemoryWait = 2 * time.Minute

var ErrMemoryPressureTimeout = errors.New("native generation: memory is still busy; retry the request")
var ErrSelectionChanged = errors.New("native generation: model selection changed while waiting for memory")
var ErrMemoryProbe = errors.New("native generation: macOS memory headroom is unavailable")

func (p *Runtime) waitForLiveMemory(ctx context.Context, selection modelstore.Selection, capacity *liveLoadError, deadline time.Time, warning *memoryEnvelope) error {
	ticks := time.NewTicker(time.Second)
	defer ticks.Stop()
	tick := workcount.StartPoll(ctx, "llm/providers/nativegen.Runtime.waitForLiveMemory", time.Second)
	defer tick.Stop()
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
			tick.Wake()
			current, err := p.config.ModelStore.Selection()
			if err != nil {
				return err
			}
			if !sameSelection(current, selection) {
				return ErrSelectionChanged
			}
			var available uint64
			if capacity.renderer {
				available, err = p.rendererBudget()
			} else {
				available, _, err = p.loadBudget(warning, 0)
			}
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
