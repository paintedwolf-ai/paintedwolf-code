package nativegen

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	execpkg "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/inference/driverenv"
	"github.com/lycaon/lycaon/internal/modelstore"
)

// preflight runs under the runtime gate. Only token IDs survive a cold render.
func (p *Runtime) preflight(ctx context.Context, model string, render renderRequest) (*preparedPrompt, error) {
	if err := p.validate(); err != nil {
		return nil, err
	}
	lease, err := p.config.ModelStore.AcquireLease(model, p.config.Backend, "prompt-measurement", p.generation)
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	selection := modelstore.Selection{Model: model, Revision: lease.Manifest.Revision, Device: p.config.Backend}
	artifact, err := runtimeArtifactID(lease.Manifest)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(render)
	if err != nil {
		return nil, err
	}
	if len(body) > maxFrameBytes {
		return nil, errors.New("native generation: render request exceeds its bound")
	}
	key := sha256.Sum256(body)
	if cached := p.prepared; cached != nil && cached.artifact == artifact && cached.key == key && sameSelection(cached.selection, selection) && cached.generation == p.generation {
		return cached, nil
	}
	var measured measuredResult
	if p.loaded != nil && p.loaded.model == model && p.loaded.process.lease.Manifest.Revision == selection.Revision {
		measured, err = p.measure(ctx, render)
	} else {
		if p.loaded != nil {
			selected, err := p.config.ModelStore.Selection()
			if err != nil {
				return nil, err
			}
			if !sameSelection(selected, selection) {
				return nil, ErrSelectionChanged
			}
			// A superseded resident cannot serve this request. Release its CPU
			// and device reservations before starting the replacement renderer.
			p.unload(ctx)
		}
		measured, err = p.measureCold(ctx, lease, artifact, body)
	}
	if err != nil {
		return &preparedPrompt{selection: selection}, err
	}
	p.prepared = &preparedPrompt{artifact: artifact, selection: selection, key: key, generation: p.generation, measurement: measured}
	return p.prepared, nil
}

func (p *Runtime) measureCold(ctx context.Context, lease *modelstore.Lease, artifact string, body []byte) (measuredResult, error) {
	need := &liveLoadError{phase: "measure", reason: "waiting for memory to measure the prompt", renderer: true, host: startupHostBytes, required: startupHostBytes}
	available, err := p.rendererBudget()
	if err != nil {
		return measuredResult{}, err
	}
	if available < need.required {
		need.available = &available
		return measuredResult{}, need
	}
	reservation, err := p.config.HostMemory.Reserve(startupHostBytes)
	if err != nil {
		if errors.Is(err, inference.ErrCapacity) && startupHostBytes <= p.config.HostMemory.Snapshot().CapacityBytes {
			return measuredResult{}, need
		}
		return measuredResult{}, err
	}
	defer reservation.Release()
	if err := lease.AuditFiles(ctx, "tokenizer_config.json", "tokenizer.json", "chat_template.jinja"); err != nil {
		return measuredResult{}, err
	}
	environment, cleanup, err := driverenv.Prepare(configlayout.EngineRoot())
	if err != nil {
		return measuredResult{}, err
	}
	defer cleanup()
	out, _, code, err := execpkg.RunSeparate(ctx, p.config.BinaryPath, []string{"--measure-only", lease.CheckpointDir(), "--artifact-id", artifact}, execpkg.ExecOpts{
		Launch: execpkg.HostLaunch("generation_engine"), Timeout: 2 * time.Minute, AppendEnv: environment, MaxOutputBytes: maxFrameBytes, Stdin: &execpkg.StdinSpec{Reader: io.NopCloser(bytes.NewReader(body))},
	})
	if canceled := ctx.Err(); canceled != nil {
		return measuredResult{}, canceled
	}
	if err != nil {
		return measuredResult{}, err
	}
	if code != 0 {
		return measuredResult{}, fmt.Errorf("native generation: CPU prompt measurement exited with status %d", code)
	}
	var measured measuredResult
	if err := decodeStrict(out, &measured); err != nil {
		return measuredResult{}, err
	}
	if err := measured.validate(); err != nil {
		return measuredResult{}, err
	}
	return measured, nil
}

// Cold measurement touches CPU pages and exits before model admission. It can
// run during a pressure warning when those pages leave the emergency margin.
func (p *Runtime) rendererBudget() (uint64, error) {
	if p.config.Backend != "mlx" {
		return math.MaxUint64, nil
	}
	m, err := p.systemMemory()
	if err != nil {
		return 0, err
	}
	available := m.AvailableBytes - min(m.AvailableBytes, liveLoadHeadroomBytes)
	if m.Pressure == inference.PressureCritical {
		return 0, &liveLoadError{
			phase: "measure", pressure: "critical", reason: "macOS is under critical memory pressure; waiting to measure the prompt",
			renderer: true, host: startupHostBytes, required: startupHostBytes, available: &available,
		}
	}
	return available, nil
}
