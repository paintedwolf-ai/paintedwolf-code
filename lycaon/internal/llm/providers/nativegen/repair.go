package nativegen

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/modelstore"
)

// Repair releases the reader before replacing and loading the packaged revision.
func (p *Runtime) Repair(ctx context.Context) error {
	ctx, release, err := p.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := p.validate(); err != nil {
		return err
	}
	selection, err := p.config.ModelStore.Selection()
	if err != nil {
		return err
	}
	interrupted, err := p.interruptedMLXRuntime(selection.Model)
	if err != nil {
		return err
	}
	if !interrupted && p.config.SeedDirectory == "" {
		return errors.New("native generation: packaged model seed is unavailable")
	}
	if selection.Model == "" {
		return errors.New("select a local model to repair")
	}
	p.publishReadiness("repairing", "none")
	p.unload(ctx)
	if interrupted {
		return p.requestLoad(ctx, selection, true)
	}
	target := modelstore.Slot{Model: selection.Model, Device: p.config.Backend}
	if err := p.config.ModelStore.RepairBundle(ctx, p.config.SeedDirectory, target); err != nil {
		p.settleReadiness(err)
		return err
	}
	selection, err = p.config.ModelStore.Selection()
	if err != nil {
		p.settleReadiness(err)
		return err
	}
	return p.requestLoad(ctx, selection, false)
}

func (p *Runtime) interruptedMLXRuntime(model string) (bool, error) {
	if p.config.Backend != "mlx" || model == "" {
		return false, nil
	}
	if p.loaded != nil {
		select {
		case <-p.loaded.process.done:
		default:
			return false, nil
		}
	}
	active, err := p.config.ModelStore.Active()
	if err != nil {
		return false, err
	}
	manifest, ok := active[model+"/mlx"]
	if !ok {
		return false, nil
	}
	identity, err := runtimeArtifactID(manifest)
	if err != nil {
		return false, err
	}
	return p.config.ModelStore.InterruptedMLXRuntime(identity)
}
