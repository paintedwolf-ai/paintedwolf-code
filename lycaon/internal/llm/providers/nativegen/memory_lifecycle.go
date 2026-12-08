package nativegen

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/modelstore"
	"github.com/lycaon/lycaon/internal/workcount"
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

func (p *Runtime) maintainMemory(ctx context.Context) {
	ticks := time.NewTicker(memoryCheckInterval)
	defer ticks.Stop()
	tick := workcount.StartPeriodic("llm/providers/nativegen.Runtime.maintainMemory", memoryCheckInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks.C:
			tick.Wake()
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
	if memory.Pressure == inference.PressureWarning && p.loaded.preparing(ctx, &p.config) {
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
	slog.InfoContext(ctx, "parking idle local model", "revision", lease.Revision, "pressure", memory.Pressure, "available_bytes", memory.AvailableBytes, "window", p.ContextWindow())
	p.unload(ctx)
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
