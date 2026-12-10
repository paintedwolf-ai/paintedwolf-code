package nativegen

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/turnclass"
	"github.com/lycaon/lycaon/pkg/api"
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
		Thinking:      &modelinfo.ThinkingCapabilities{State: api.ThinkingCapabilityStateUnsupported, Source: "nativegen"},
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
		window := p.runtime.config.ContextLimit
		if entry.ContextLength <= 0 || entry.ContextLength > window || entry.ContextLengthSource == "native-runtime" {
			entry.ContextLength = window
		}
	}
	return entry, ok
}

func artifactModelEntry(artifact string) modelinfo.Entry {
	entry := DefaultModelEntry()
	if artifact == stock12BManifest {
		entry.AgentToolMaxTokens = 4096
	}
	return entry
}

func attemptCeiling(artifact string, agentTools bool) int {
	if agentTools {
		return artifactModelEntry(artifact).AgentToolMaxTokens
	}
	return 0
}

func (p *Provider) requestedOutput(req modelcall.CompletionRequest) int {
	entry, _ := p.Catalog.ModelEntry(p.ResolveModel(req))
	return modelcall.CapOutputTokens(outputLimit(req), entry.MaxTokens, entry.ProviderMaxTokens)
}

func outputLimit(req modelcall.CompletionRequest) int {
	if req.MaxTokens == 0 && modelcall.ClassifyTurn(req) == turnclass.Open {
		return DefaultOutputReserveTokens
	}
	return modelcall.CompletionTokenLimit(req, MaxOutputReserveTokens, DefaultOutputReserveTokens, modelcall.ThinkOff, false)
}

// DiscoverModels reads the installed revision without occupying the runtime gate.
func (p *Runtime) DiscoverModels(ctx context.Context) ([]modelinfo.Entry, error) {
	if p == nil {
		return nil, errors.New("native generation: host runtime is unavailable")
	}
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
	if state.Active == nil || state.Active.Revision != selection.Revision {
		return nil, errors.New("native generation: selected model changed during discovery")
	}
	artifact, err := runtimeArtifactID(*state.Active)
	if err != nil {
		return nil, err
	}
	entry := artifactModelEntry(artifact)
	entry.ID = selection.Model
	entry.ContextLength = p.config.ContextLimit
	entry.ContextLengthSource = "native-configured-limit"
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
