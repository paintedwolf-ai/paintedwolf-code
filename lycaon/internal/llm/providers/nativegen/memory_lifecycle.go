package nativegen

import (
	"context"
	"errors"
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
	required  uint64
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
	p.deferred = &deferredLoad{selection: selection, required: capacity.required, repair: repair}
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

func (p *Runtime) publishWaitingForMemory(err error) {
	p.readiness.Store(&Readiness{State: "insufficient_memory", Action: "none", Detail: err.Error()})
}

type generationAdmission struct {
	ctx     context.Context
	release func()
	wait    time.Duration
	loading time.Duration
	readyAt time.Time
}

// acquireGeneration waits for transient memory pressure without holding the
// runtime gate, so a person can cancel the turn or change the selection.
func (p *Runtime) acquireGeneration(ctx context.Context, model string, priority inference.Priority) (generationAdmission, error) {
	started := time.Now()
	var loading time.Duration
	var waitingFor modelstore.Selection
	for {
		work, release, err := p.acquire(ctx)
		if err != nil {
			return generationAdmission{}, err
		}
		if waitingFor.Model != "" {
			selection, err := p.config.ModelStore.Selection()
			if err != nil {
				release()
				return generationAdmission{}, err
			}
			if !sameSelection(selection, waitingFor) {
				release()
				return generationAdmission{}, errors.New("native generation: model selection changed while waiting for memory")
			}
		}
		loadStarted := time.Now()
		err = p.ensureLoaded(work, model)
		readyAt := time.Now()
		loading += readyAt.Sub(loadStarted)
		if err == nil {
			return generationAdmission{
				ctx: work, release: release, wait: readyAt.Sub(started) - loading,
				loading: loading, readyAt: readyAt,
			}, nil
		}
		var capacity *liveLoadError
		if p.config.Backend != "mlx" || priority != inference.Foreground || !errors.As(err, &capacity) {
			release()
			return generationAdmission{}, err
		}
		waitingFor, err = p.config.ModelStore.Selection()
		release()
		if err != nil {
			return generationAdmission{}, err
		}
		if err := p.waitForLiveMemory(ctx, capacity.required); err != nil {
			return generationAdmission{}, err
		}
	}
}

func (p *Runtime) waitForLiveMemory(ctx context.Context, required uint64) error {
	ticks := time.NewTicker(memoryCheckInterval)
	defer ticks.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.lifetime.Done():
			return p.lifetime.Err()
		case <-ticks.C:
			available, err := p.liveLoadBudget()
			if err == nil && available >= required {
				return nil
			}
		}
	}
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
	if err != nil || !memory.UnderPressure {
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
	if err != nil || available < pending.required {
		return
	}
	if err := p.requestLoad(ctx, selection, pending.repair); errors.Is(err, context.Canceled) && p.lifetime.Err() == nil {
		// Foreground work can preempt the background attempt.
		p.deferred = pending
		p.publishWaitingForMemory(&liveLoadError{reason: "the model is waiting for memory"})
	}
}
