package nativegen

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/modelstore"
	"github.com/lycaon/lycaon/pkg/api"
)

type measuredResult struct {
	renderedResult
	InputTokens int `json:"input_tokens"`
}

type preparedPrompt struct {
	artifact    string
	selection   modelstore.Selection
	key         [32]byte
	generation  uint64
	measurement measuredResult
}

func (p *Provider) RequestBudget(ctx context.Context, req modelcall.CompletionRequest) modelcall.RequestBudget {
	budget := modelcall.RequestBudget{Output: p.requestedOutput(req)}
	if p.runtime == nil {
		budget.Err = errors.New("native generation: host runtime is unavailable")
		return budget
	}
	if len(req.Messages) == 0 {
		// Frame-only measurement retains the template's empty user turn.
		req.Messages = []api.Message{{Role: api.MessageRoleUser}}
	}
	render, err := prepareRender(req)
	if err != nil {
		budget.Err = err
		return budget
	}
	admission := requestAdmission{maximum: budget.Output}
	_, release, err := admission.acquirePrompt(ctx, p.runtime, p.ResolveModel(req), render, requestPriority(req), nil)
	if err != nil {
		budget.Err = err
		return budget
	}
	defer release()
	if target := req.RecoveryTarget; target != nil && target.Artifact != admission.prepared.artifact {
		budget.Err = ErrSelectionChanged
		return budget
	}
	budget.AttemptCeiling = attemptCeiling(admission.prepared.artifact, req.AgentToolAttempt && req.ToolsCallable())
	budget.Output = modelcall.CapOutputTokens(budget.Output, budget.AttemptCeiling, 0)
	budget.Input, budget.Window, budget.Exact = admission.prepared.measurement.InputTokens, p.runtime.config.ContextLimit, true
	return budget
}

func (p *Runtime) measure(ctx context.Context, render renderRequest) (measuredResult, error) {
	body, err := json.Marshal(render)
	if err != nil {
		return measuredResult{}, err
	}
	key := sha256.Sum256(body)
	if cached := p.prepared; cached != nil && cached.key == key && cached.generation == p.generation {
		return cached.measurement, nil
	}
	var measured measuredResult
	if err := p.loaded.process.call(ctx, command{Method: "measure", Request: render}, "measured", inference.Foreground, false, &measured); err != nil {
		return measuredResult{}, err
	}
	p.prepared = &preparedPrompt{key: key, generation: p.generation, measurement: measured}
	return measured, nil
}

func (m *measuredResult) validate() error {
	if m.InputTokens < 1 || m.InputTokens > 4<<20 || m.CheckpointTokens < 0 || m.CheckpointTokens >= DefaultContextWindowTokens || m.CheckpointTokens >= m.InputTokens {
		return errors.New("native generation: invalid measured context")
	}
	if m.InputTokens > DefaultContextWindowTokens {
		if len(m.PromptTokens) != 0 || m.CheckpointTokens != 0 {
			return errors.New("native generation: oversized measurement retained tokens")
		}
		return nil
	}
	if len(m.PromptTokens) != m.InputTokens {
		return errors.New("native generation: measurement count differs from tokens")
	}
	for _, token := range m.PromptTokens {
		if token >= 262144 {
			return errors.New("native generation: invalid measured token")
		}
	}
	return nil
}

// acquirePrompt returns the measured revision under the runtime gate. A cold
// renderer waiting for RAM owns neither a model lease nor a compute permit.
func (a *requestAdmission) acquirePrompt(ctx context.Context, p *Runtime, model string, render renderRequest, priority inference.Priority, timing *attemptTiming) (context.Context, func(), error) {
	for {
		work, release, err := p.acquireRequest(ctx, priority)
		if err != nil {
			return nil, nil, err
		}
		if timing != nil {
			timing.acquired = time.Now()
		}
		if a.selection.Model != "" {
			current, err := p.config.ModelStore.Selection()
			if err != nil || !sameSelection(current, a.selection) {
				release()
				return nil, nil, errors.Join(ErrSelectionChanged, err)
			}
		}
		if a.prepared != nil {
			return work, release, nil
		}
		measured, err := p.preflight(work, model, render)
		if err == nil {
			// A separate host can publish a new selection while the CPU renderer runs.
			current, err := p.config.ModelStore.Selection()
			if err != nil || !sameSelection(current, measured.selection) {
				p.prepared = nil
				release()
				return nil, nil, errors.Join(ErrSelectionChanged, err)
			}
			a.prepared, a.selection = measured, measured.selection
			return work, release, nil
		}
		var capacity *liveLoadError
		if measured == nil || priority != inference.Foreground || p.config.Backend != "mlx" ||
			(!errors.As(err, &capacity) && !errors.Is(err, ErrMemoryProbe)) {
			release()
			return nil, nil, err
		}
		a.selection = measured.selection
		if capacity == nil {
			capacity = &liveLoadError{phase: "measure", renderer: true, required: startupHostBytes}
		}
		if err := a.wait(ctx, p, release, err, capacity, nil); err != nil {
			return nil, nil, err
		}
	}
}
