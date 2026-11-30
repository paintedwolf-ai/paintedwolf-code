package nativegen

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/modelstore"
)

const (
	// DefaultModelID identifies the Small tier in signed artifacts and settings.
	DefaultModelID = "gemma4-e4b-paintedwolf"
	// DefaultContextWindowTokens caps the artifact context window.
	DefaultContextWindowTokens = 65536
	// DefaultOutputReserveTokens applies to an open turn without an explicit budget.
	DefaultOutputReserveTokens = 2048
	// MaxOutputReserveTokens bounds requested completion tokens on the local model.
	MaxOutputReserveTokens = modelcall.OrchestrationMaxTokens
)

// ErrContextCapacityExceeded includes the requested output reserve.
var ErrContextCapacityExceeded = errors.New("native generation: request exceeds admitted context capacity")

// DefaultModelEntry returns the catalog descriptor for the Gemma 4 E4B tier.
func DefaultModelEntry() modelinfo.Entry {
	return modelinfo.Entry{
		Thinking:      &modelinfo.ThinkingCapabilities{State: "unsupported", Source: "nativegen"},
		ID:            DefaultModelID,
		ContextLength: DefaultContextWindowTokens,
		MaxTokens:     MaxOutputReserveTokens,
		Callable:      modelinfo.Evidence(modelinfo.CapabilitySupported, "nativegen"),
		Capabilities: modelinfo.ModelCapabilities{
			Chat:             modelinfo.Evidence(modelinfo.CapabilitySupported, "nativegen"),
			Streaming:        modelinfo.Evidence(modelinfo.CapabilitySupported, "nativegen"),
			Tools:            modelinfo.Evidence(modelinfo.CapabilitySupported, "nativegen"),
			StructuredOutput: modelinfo.Evidence(modelinfo.CapabilitySupported, "nativegen"),
			PromptCaching:    modelinfo.Evidence(modelinfo.CapabilitySupported, "nativegen"),
			Vision:           modelinfo.Evidence(modelinfo.CapabilityUnsupported, "nativegen"),
			Reasoning:        modelinfo.Evidence(modelinfo.CapabilityUnsupported, "nativegen"),
		},
	}
}

func (p *Provider) ModelEntry(model string) (modelinfo.Entry, bool) {
	entry, ok := p.Catalog.ModelEntry(model)
	if !ok && KnownModel(model) {
		entry = DefaultModelEntry()
		entry.ID = model
		ok = true
	}
	if ok && p.runtime != nil {
		window := p.runtime.ContextWindow()
		if entry.ContextLength <= 0 || entry.ContextLength > window {
			entry.ContextLength = window
		}
	}
	return entry, ok
}

func outputLimit(req modelcall.CompletionRequest) int {
	if req.MaxTokens == 0 && modelcall.ClassifyTurn(req) == modelcall.TurnClassOpen {
		return DefaultOutputReserveTokens
	}
	return modelcall.CompletionTokenLimit(req, MaxOutputReserveTokens, DefaultOutputReserveTokens, modelcall.ThinkOff, false)
}

type catalogAdmission struct {
	selection modelstore.Selection
	window    int
}

// DiscoverModels advertises the selected installed MLX revision without competing
// for the GPU. Other backends report successfully admitted models.
func (p *Runtime) DiscoverModels(ctx context.Context) ([]modelinfo.Entry, error) {
	if p == nil {
		return nil, errors.New("native generation: host runtime is unavailable")
	}
	if p.config.Backend == "mlx" {
		return p.discoverInstalledMLX(ctx)
	}
	ctx, release, err := p.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if p.config.ModelStore == nil {
		return nil, errors.New("native generation: model store is unavailable")
	}
	selection, err := p.config.ModelStore.Selection()
	if err != nil {
		return nil, err
	}
	if selection.Model == "" || selection.Device != p.config.Backend || !KnownModel(selection.Model) {
		return nil, nil
	}
	switch {
	case p.deferred != nil && sameSelection(p.deferred.selection, selection):
		return nil, nil
	case p.parked != nil && sameSelection(p.parked.selection, selection):
		// Catalog reads must not undo cancellation or reclaim yielded memory.
		if !p.parked.admitted {
			return nil, nil
		}
	default:
		if err := p.ensureLoaded(ctx, selection.Model); err != nil {
			return nil, err
		}
	}
	entry := DefaultModelEntry()
	entry.ID = selection.Model
	entry.ContextLength = p.ContextWindow()
	entry.ContextLengthSource = "native-runtime"
	return []modelinfo.Entry{entry}, nil
}

func (p *Runtime) discoverInstalledMLX(ctx context.Context) ([]modelinfo.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := p.lifetime.Err(); err != nil {
		return nil, err
	}
	store := p.config.ModelStore
	if store == nil {
		return nil, errors.New("native generation: model store is unavailable")
	}
	selection, err := store.Selection()
	if err != nil {
		return nil, err
	}
	if selection.Model == "" || selection.Device != p.config.Backend || !KnownModel(selection.Model) {
		return nil, nil
	}
	if err := p.validate(); err != nil {
		return nil, err
	}
	state := store.Status(selection.Model, selection.Device)
	if state.State != modelstore.StateReady {
		return nil, errors.New(state.Reason)
	}
	if state.Active.Revision != selection.Revision {
		return nil, errors.New("native generation: selected model changed during discovery")
	}
	entry := DefaultModelEntry()
	entry.ID = selection.Model
	entry.ContextLength = p.config.ContextLimit
	entry.ContextLengthSource = "native-configured-limit"
	if admitted := p.catalogAdmission.Load(); admitted != nil && sameSelection(admitted.selection, selection) {
		entry.ContextLength = admitted.window
		entry.ContextLengthSource = "native-runtime"
	}
	return []modelinfo.Entry{entry}, nil
}

// ResolveModel follows the installed selection for unassigned requests.
func (p *Provider) ResolveModel(req modelcall.CompletionRequest) string {
	if req.Model == "" && p.runtime != nil && p.runtime.config.ModelStore != nil {
		selection, err := p.runtime.config.ModelStore.Selection()
		if err == nil {
			return selection.Model
		}
	}
	return p.Catalog.ResolveModel(req)
}
