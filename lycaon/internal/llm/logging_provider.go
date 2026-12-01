package llm

import (
	"context"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/observability"
)

type loggingProvider struct {
	inner modelcall.Provider
}

func wrapProviderIfDebug(p modelcall.Provider) modelcall.Provider {
	if p == nil || !observability.LLMDebugEnabled() {
		return p
	}
	if _, ok := p.(*loggingProvider); ok {
		return p
	}
	return &loggingProvider{inner: p}
}

func (p *loggingProvider) ID() string { return p.inner.ID() }

func (p *loggingProvider) CapacityGroup() *modelcall.CapacityGroup {
	return modelcall.ProviderCapacity(p.inner)
}

func (p *loggingProvider) Models() []modelcall.ModelInfo { return p.inner.Models() }

func (p *loggingProvider) Profile() providerprofile.Profile { return p.inner.Profile() }

func (p *loggingProvider) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if req.ControlCapture == nil {
		req.ControlCapture = &modelcall.RequestControlCapture{}
	}
	return captureLLMComplete(p.inner.ID(), p.inner.Profile(), req, func() (*modelcall.Completion, error) {
		return p.inner.Complete(ctx, req)
	})
}

func (p *loggingProvider) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	if req.ControlCapture == nil {
		req.ControlCapture = &modelcall.RequestControlCapture{}
	}
	return captureLLMStream(ctx, p.inner.ID(), p.inner.Profile(), req, func() (<-chan modelcall.StreamChunk, error) {
		return p.inner.Stream(ctx, req)
	})
}

var _ modelcall.Provider = (*loggingProvider)(nil)

type loggingClient struct {
	inner      modelcall.LLMClient
	providerID string
}

// WrapLLMClientIfDebug wraps inner when LYCAON_LLM_DEBUG is enabled.
func WrapLLMClientIfDebug(inner modelcall.LLMClient, providerID string) modelcall.LLMClient {
	if inner == nil || !observability.LLMDebugEnabled() {
		return inner
	}
	if _, ok := inner.(*loggingClient); ok {
		return inner
	}
	if providerID == "" {
		providerID = "unknown"
	}
	return &loggingClient{inner: inner, providerID: providerID}
}

func (c *loggingClient) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return captureLLMComplete(c.providerID, providerprofile.Default(), req, func() (*modelcall.Completion, error) {
		return c.inner.Complete(ctx, req)
	})
}

func (c *loggingClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return captureLLMStream(ctx, c.providerID, providerprofile.Default(), req, func() (<-chan modelcall.StreamChunk, error) {
		return c.inner.Stream(ctx, req)
	})
}

var _ modelcall.LLMClient = (*loggingClient)(nil)

func (p *loggingProvider) RequestBudget(ctx context.Context, req modelcall.CompletionRequest) modelcall.RequestBudget {
	if reporter, ok := p.inner.(modelcall.RequestBudgetReporter); ok {
		return reporter.RequestBudget(ctx, req)
	}
	return modelcall.RequestBudget{Input: modelcall.EstimateRequestInput(req), Output: modelcall.CompletionTokenLimit(req, 0, modelcall.OrchestrationMaxTokens, req.Think, false), Headroom: 1024}
}

func (p *loggingProvider) CloseIdleConnections() { closeProviderIdleConnections(p.inner) }
