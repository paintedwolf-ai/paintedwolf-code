package nativegen

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/modelstore"
)

const startupHostBytes = 512 << 20

func (p *Runtime) ensureLoaded(ctx context.Context, model string) error {
	return p.ensureLoadedWithRecovery(ctx, model, "")
}

func (p *Runtime) ensureLoadedWithRecovery(ctx context.Context, model, repairRevision string) (err error) {
	return p.ensureWindow(ctx, model, repairRevision, windowRequest{}, "", nil)
}

func (p *Runtime) ensureWindow(ctx context.Context, model, repairRevision string, request windowRequest, expectedArtifact string, warning *warningEnvelope) (err error) {
	if p.loaded != nil && p.loaded.model != model {
		selection, selectionErr := p.config.ModelStore.Selection()
		if selectionErr != nil {
			return selectionErr
		}
		if selection.Model != model {
			return errors.New("native generation: requested tier is not selected")
		}
	}
	defer func() {
		if pending := p.deferred; pending != nil && pending.selection.Model == model {
			if err == nil {
				p.deferred = nil
			} else if errors.Is(err, inference.ErrCapacity) {
				p.publishWaitingForMemory(err)
				return
			}
		}
		p.settleReadiness(err)
	}()
	return p.loadModel(ctx, model, repairRevision, request, expectedArtifact, warning)
}

func (p *Runtime) loadModel(ctx context.Context, model, repairRevision string, request windowRequest, expectedArtifact string, warning *warningEnvelope) error {
	if err := p.validate(); err != nil {
		return err
	}
	if p.loaded != nil {
		select {
		case <-p.loaded.process.done:
			p.unload(ctx)
		default:
			if p.loaded.model == model {
				active, err := p.config.ModelStore.Active()
				if err != nil {
					p.unload(ctx)
					return err
				}
				manifest, ok := active[model+"/"+p.config.Backend]
				if ok && manifest.Revision == p.loaded.process.lease.Manifest.Revision && p.ContextWindow() >= request.minimum {
					if expectedArtifact != "" {
						got, err := runtimeArtifactID(manifest)
						if err != nil {
							return err
						}
						if got != expectedArtifact {
							return ErrSelectionChanged
						}
					}
					return nil
				}
			}
			p.unload(ctx)
		}
	}
	p.publishReadiness("loading", "none")
	runtime := &p.config
	device, err := runtime.Devices.Bind(runtime.PhysicalDevice)
	if err != nil {
		return err
	}
	p.generation++
	lease, err := runtime.ModelStore.AcquireLease(model, runtime.Backend, "local-generation", p.generation)
	if err != nil {
		return err
	}
	artifact, err := runtimeArtifactID(lease.Manifest)
	if err != nil {
		lease.Release()
		return err
	}
	if expectedArtifact != "" && expectedArtifact != artifact {
		lease.Release()
		return ErrSelectionChanged
	}
	retryInterrupted := repairRevision != "" && repairRevision == lease.Manifest.Revision
	if runtime.Backend == "mlx" && !retryInterrupted {
		interrupted, err := runtime.ModelStore.InterruptedMLXRuntime(artifact)
		if err != nil {
			lease.Release()
			return err
		}
		if interrupted {
			lease.Release()
			return modelstore.ErrInterruptedMLXRuntime
		}
	}
	available, underWarning, err := p.loadBudget(warning, 0)
	if err != nil {
		lease.Release()
		return err
	}
	if err := lease.Audit(ctx); err != nil {
		lease.Release()
		return err
	}
	reservation, err := runtime.HostMemory.Reserve(startupHostBytes)
	if err != nil {
		lease.Release()
		if errors.Is(err, inference.ErrCapacity) && runtime.HostMemory.Snapshot().CapacityBytes >= startupHostBytes {
			return &liveLoadError{phase: "reservation", reason: "another local model holds memory needed to start the runtime", host: startupHostBytes}
		}
		return err
	}
	var attempt io.Closer
	if runtime.Backend == "mlx" {
		attempt, err = runtime.ModelStore.BeginMLXRuntime(artifact, retryInterrupted)
		if err != nil {
			reservation.Release()
			lease.Release()
			return err
		}
	}
	spec := processSpec{binary: runtime.BinaryPath, directory: lease.CheckpointDir(), artifact: artifact,
		metallib: runtime.MetalLibrary, pci: runtime.PhysicalDevice.Address, attempt: attempt}
	child, err := startProcess(ctx, spec, lease, device, "local-generation", p.generation)
	if err != nil {
		reservation.Release()
		if attempt != nil {
			err = errors.Join(err, attempt.Close())
		}
		return err
	}
	if err := child.retain(reservation); err != nil {
		child.close()
		return err
	}
	loaded, err := p.initialize(ctx, child, artifact, available, request, warning, underWarning)
	if err != nil {
		child.close()
		return err
	}
	p.loaded = &loadedProcess{process: child, model: model, sampling: loaded.Sampling}
	if runtime.Backend == "mlx" {
		p.catalogAdmission.Store(&catalogAdmission{
			selection: modelstore.Selection{Model: lease.Manifest.Model, Device: lease.Manifest.Device, Revision: lease.Manifest.Revision},
			window:    loaded.ContextTokens,
		})
	}
	p.parked = nil
	return nil
}

func runtimeArtifactID(manifest modelstore.Manifest) (string, error) {
	identity, err := modelstore.SigningBytes(manifest)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(identity)
	return hex.EncodeToString(digest[:]), nil
}

func (p *Runtime) initialize(ctx context.Context, child *rpcProcess, artifact string, available uint64, request windowRequest, warning *warningEnvelope, underWarning bool) (loadedResult, error) {
	runtime := &p.config
	var hello helloResult
	if err := child.call(ctx, command{Method: "hello"}, "hello", inference.Foreground, false, &hello); err != nil {
		return loadedResult{}, err
	}
	if (runtime.SharedWorkspaceBytes > 0 && !hello.QuiescentMemory) || hello.Protocol != protocolVersion || hello.ArtifactID != artifact || hello.Backend != runtime.Backend {
		return loadedResult{}, errors.New("native generation: runtime identity mismatch")
	}
	actual, err := runtime.Devices.Bind(hello.PhysicalDevice)
	if err != nil || actual != child.device {
		return loadedResult{}, errors.New("native generation: physical device mismatch")
	}
	limits, err := p.admitContext(ctx, child, available, request, warning, underWarning)
	if err != nil {
		return loadedResult{}, err
	}
	var loaded loadedResult
	if err := child.call(ctx, limits, "loaded", inference.Foreground, true, &loaded); err != nil {
		return loadedResult{}, err
	}
	if loaded.ContextTokens != limits.ContextTokens || loaded.PrefillChunk != p.config.PrefillChunk || math.IsNaN(float64(loaded.Sampling.Temperature)) || math.IsInf(float64(loaded.Sampling.Temperature), 0) || loaded.Sampling.Temperature < 0 || !(loaded.Sampling.TopP > 0 && loaded.Sampling.TopP <= 1) || loaded.Sampling.TopK > 262144 {
		return loadedResult{}, errors.New("native generation: runtime execution settings mismatch")
	}
	p.window.Store(int64(loaded.ContextTokens))
	return loaded, nil
}

func reserveLoaded(child *rpcProcess, runtime *RuntimeConfig, plan resourcePlan) error {
	// The decision partition retains the physical workspace across both process lifetimes.
	deviceBytes := plan.DeviceReservationBytes - min(plan.WorkspaceBytes, runtime.SharedWorkspaceBytes)
	reservations, err := inference.ReserveMemory(runtime.HostMemory, runtime.DeviceMemory,
		plan.HostReservationBytes-startupHostBytes, deviceBytes, runtime.UnifiedMemory)
	if err != nil {
		return err
	}
	return child.retain(reservations...)
}
