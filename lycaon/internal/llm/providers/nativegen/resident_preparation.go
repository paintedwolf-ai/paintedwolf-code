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
		p.warningForArtifact(loaded.process, p.ContextWindow()) == nil || !loaded.selected(&p.config) {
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

func (loaded *loadedProcess) selected(config *RuntimeConfig) bool {
	selected, err := config.ModelStore.Selection()
	return err == nil && selected.Model == loaded.model && selected.Device == config.Backend &&
		selected.Revision == loaded.process.lease.Manifest.Revision
}

func (loaded *loadedProcess) preparing(ctx context.Context, config *RuntimeConfig) bool {
	var active bool
	loaded.preparations.Range(func(key, value any) bool {
		active = key.(context.Context).Err() == nil && value.(func(context.Context) bool)(ctx)
		return !active
	})
	return active && loaded.selected(config) && loaded.process.beforeGrowth != nil &&
		loaded.process.beforeGrowth(loaded.process.memory, inference.Foreground) == nil
}
