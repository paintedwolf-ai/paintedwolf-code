// Package nativegen drives the admitted local generation service.
package nativegen

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/modelstore"
)

// RuntimeConfig binds the packaged adapter to host-owned resource admission.
type RuntimeConfig struct {
	PhysicalBytes        uint64
	DecisionDeviceBytes  uint64
	Pins                 []modelstore.ModelPin
	ContextLimit         int
	PrefillChunk         int
	BinaryPath           string
	MetalLibrary         string
	Backend              string
	PhysicalDevice       inference.PhysicalDevice
	Devices              *inference.Devices
	HostMemory           *inference.MemoryBudget
	DeviceMemory         *inference.MemoryBudget
	UnifiedMemory        bool
	SharedWorkspaceBytes uint64
	SeedDirectory        string
	ModelStore           *modelstore.Store

	// SystemMemory overrides the Apple Silicon headroom probe.
	SystemMemory func() (inference.LiveMemory, error)
}

type Options struct {
	Runtime *Runtime
	Models  []modelinfo.Entry
}

type Provider struct {
	modelcall.Catalog
	id      string
	runtime *Runtime
}

func New(id string, opts Options) *Provider {
	if len(opts.Models) == 0 {
		opts.Models = []modelinfo.Entry{DefaultModelEntry()}
	}
	return &Provider{id: id, runtime: opts.Runtime, Catalog: modelcall.NewCatalog("nativegen", opts.Models)}
}

type loadedProcess struct {
	preparations sync.Map // scoped preparation context to current route check
	process      *rpcProcess
	model        string
	sampling     samplingDefaults
	request      uint64
}

// Runtime retains one model process across provider snapshots and roles.
type Runtime struct {
	memoryEnvelopes   []memoryEnvelope
	transfers         transferState
	capacity          *modelcall.CapacityGroup
	config            RuntimeConfig
	lifetime          context.Context
	cancel            context.CancelFunc
	gate              chan struct{}
	admissionMu       sync.Mutex
	foreground        int
	preparationCancel context.CancelFunc
	loaded            *loadedProcess
	prepared          *preparedPrompt
	generation        uint64
	window            atomic.Int64
	catalogAdmission  atomic.Pointer[catalogAdmission]
	// Model memory lifecycle fields are protected by gate.
	deferred        *deferredLoad
	parked          *parkedModel
	pressureSamples int
	readiness       atomic.Pointer[Readiness]
}

func NewRuntime(config RuntimeConfig) *Runtime {
	if config.Pins == nil {
		config.Pins = compiledPins()
	}
	if config.ContextLimit == 0 {
		config.ContextLimit = DefaultContextWindowTokens
	}
	if config.PrefillChunk == 0 {
		config.PrefillChunk = 128
	}
	lifetime, cancel := context.WithCancel(context.Background())
	runtime := &Runtime{capacity: modelcall.NewCapacityGroup(), config: config, lifetime: lifetime, cancel: cancel, gate: make(chan struct{}, 1)}
	runtime.memoryEnvelopes = hostMemoryEnvelopes(config)
	runtime.window.Store(int64(config.ContextLimit))
	runtime.gate <- struct{}{}
	if config.Backend == "mlx" {
		go runtime.maintainMemory(lifetime)
	}
	return runtime
}

// ContextWindow reports the admitted window once the runtime has warmed.
func (p *Runtime) ContextWindow() int { return int(p.window.Load()) }

// Warm establishes the model process and its admitted context before role selection.
func (p *Runtime) Warm(ctx context.Context, model string) error {
	ctx, release, err := p.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	return p.ensureLoaded(ctx, model)
}

func (p *Provider) ID() string { return p.id }

func (p *Provider) CapacityGroup() *modelcall.CapacityGroup {
	if p.runtime == nil {
		return nil
	}
	return p.runtime.capacity
}

func (p *Provider) Profile() providerprofile.Profile {
	profile := providerprofile.LocalInference(providerprofile.Profile{
		Thinking:      modelinfo.ThinkStyleNone,
		PromptCache:   providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheLocalKV},
		ToolCalls:     providerprofile.ToolCallsNative,
		Streaming:     providerprofile.StreamNative,
		Discovery:     providerprofile.DiscoveryNativeGeneration,
		ReasoningWire: providerprofile.ReasoningWireNone,
	})
	return profile
}

func (p *Runtime) Close() error {
	p.cancel()
	if err := p.CancelTransfer(context.Background()); err != nil {
		return err
	}
	<-p.gate
	defer func() { p.gate <- struct{}{} }()
	p.unload(p.lifetime)
	return nil
}

func (p *Runtime) unload(ctx context.Context) {
	p.pressureSamples = 0
	p.prepared = nil
	if p.loaded != nil {
		if p.config.Backend == "mlx" {
			// Run bounded device cleanup even after the caller or runtime is canceled.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), modelShutdownTimeout)
			_ = p.loaded.process.shutdown(ctx) // The process is reaped even when graceful shutdown fails.
			cancel()
		} else {
			p.loaded.process.close()
		}
		p.loaded = nil
	}
}

func (p *Runtime) validate() error {
	r := &p.config
	if r.BinaryPath == "" || r.ModelStore == nil || r.Devices == nil || r.HostMemory == nil || r.DeviceMemory == nil || r.HostMemory == r.DeviceMemory {
		return errors.New("native generation: local runtime is not configured")
	}
	if p.config.ContextLimit < 2 || p.config.ContextLimit > 65536 || p.config.PrefillChunk < 1 || p.config.PrefillChunk > 256 {
		return errors.New("native generation: invalid execution limits")
	}
	if r.SharedWorkspaceBytes > 0 && r.Backend != "mlx" {
		return errors.New("native generation: adapter cannot share transient workspace")
	}
	switch r.Backend {
	case "mlx":
		if r.PhysicalDevice.Kind != "apple_silicon" || r.MetalLibrary == "" || !r.UnifiedMemory {
			return errors.New("native generation: invalid unified-memory adapter")
		}
	case "vulkan":
		if r.PhysicalDevice.Kind != "pci" {
			return errors.New("native generation: invalid discrete-memory adapter")
		}
	default:
		return errors.New("native generation: unsupported backend")
	}
	return nil
}
