package nativegen

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/internal/inference"
)

// RetainForPreparation protects an already-resident revision during one
// foreground prompt assembly, for at most two idle sampling intervals.
func (p *Runtime) RetainForPreparation(ctx context.Context, model string, stillRouted func(context.Context) bool) func() {
	if p == nil || p.config.Backend != "mlx" || stillRouted == nil {
		return nil
	}
	_, release, ok := p.acquirePreparation(ctx)
	if !ok {
		return nil
	}
	defer release()
	loaded := p.loaded
	if loaded == nil || loaded.model != model || p.Readiness().State != "ready" ||
		p.warningForArtifact(loaded.process, p.ContextWindow()) == nil || !p.residentSelected(loaded) {
		return nil
	}
	hold, cancel := context.WithTimeout(ctx, 2*memoryCheckInterval)
	loaded.preparations.Store(hold, stillRouted)
	slog.DebugContext(ctx, "resident local foreground preparation began", "revision", loaded.process.lease.Manifest.Revision, "window", p.ContextWindow())
	return func() {
		cancel()
		loaded.preparations.Delete(hold)
	}
}

func (p *Runtime) residentSelected(loaded *loadedProcess) bool {
	selected, err := p.config.ModelStore.Selection()
	return err == nil && selected.Model == loaded.model && selected.Device == p.config.Backend &&
		selected.Revision == loaded.process.lease.Manifest.Revision
}

func (p *Runtime) preparingResident(ctx context.Context) bool {
	loaded := p.loaded
	var active bool
	loaded.preparations.Range(func(key, value any) bool {
		active = key.(context.Context).Err() == nil && value.(func(context.Context) bool)(ctx)
		return !active
	})
	return active && p.residentSelected(loaded) && loaded.process.beforeGrowth != nil &&
		loaded.process.beforeGrowth(loaded.process.memory, inference.Foreground) == nil
}
