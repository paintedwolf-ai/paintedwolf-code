package llm

import (
	"context"
	"fmt"
	"net/http"

	"github.com/lycaon/lycaon/internal/catalogruntime"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	anthropicprovider "github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	bedrockprovider "github.com/lycaon/lycaon/internal/llm/providers/bedrock"
	nativegenprovider "github.com/lycaon/lycaon/internal/llm/providers/nativegen"
	ollamaprovider "github.com/lycaon/lycaon/internal/llm/providers/ollama"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	vertexexpressprovider "github.com/lycaon/lycaon/internal/llm/providers/vertexexpress"
)

type providerBuild struct {
	localRuntime    *nativegenprovider.Runtime
	cloudflareUsage *openaicompat.CloudflareUsageCache
	discoveryClient *http.Client
	entry           CatalogEntry
	apiKey          string
	resolved        ResolvedProvider
}

var driverConstructors = map[string]catalogruntime.Factory[providerBuild, modelcall.Provider]{
	"nativegen": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return nativegenprovider.New(build.entry.ID, nativegenprovider.Options{
			Runtime: build.localRuntime,
			Models:  build.entry.Models,
		}), nil
	},
	"ollama": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return ollamaprovider.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models), nil
	},
	"anthropic": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return anthropicprovider.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models).
			WithAdaptiveOrchestrationEffort(build.entry.AdaptiveOrchestrationEffort), nil
	},
	"openai": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return openaicompat.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models).
			WithProfile(providerprofile.OpenAIVendor()).
			WithHTTPProfile(openaicompat.OpenAIHTTPProfile()), nil
	},
	"openai-compatible": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return openaicompat.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models).
			WithProfile(providerprofile.LocalInference(providerprofile.OpenAI())), nil
	},
	"azure": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return openaicompat.New(build.entry.ID, build.resolved.ChatBaseURL, build.apiKey, build.entry.Models).
			WithProfile(providerprofile.Azure()).
			WithHTTPProfile(openaicompat.AzureHTTPProfile()), nil
	},
	"bedrock": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		// A blank key selects ambient credentials.
		return bedrockprovider.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models), nil
	},
	"vertex": func(ctx context.Context, build providerBuild) (modelcall.Provider, error) {
		return openaicompat.NewVertex(ctx, build.entry.ID, build.entry.Models), nil
	},
	"vertex-express": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		// Express mode uses a key on the global endpoint.
		return vertexexpressprovider.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models), nil
	},
	"fireworks": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return openaicompat.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models).
			WithProfile(providerprofile.Fireworks()), nil
	},
	"deepinfra": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return openaicompat.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models).
			WithProfile(providerprofile.DeepInfra()), nil
	},
	"together": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return openaicompat.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models).
			WithProfile(providerprofile.Together()), nil
	},
	"gemini": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return openaicompat.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models).
			WithProfile(providerprofile.Gemini()), nil
	},
	"openrouter": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return openaicompat.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models).
			WithProfile(providerprofile.Openrouter()).
			WithExtraHeaders(OpenRouterRankingHeaders()), nil
	},
	"lmstudio": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return openaicompat.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models).
			WithProfile(providerprofile.Lmstudio()), nil
	},
	"omlx": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return openaicompat.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models).
			WithProfile(providerprofile.Omlx()), nil
	},
	"litellm-proxy": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return openaicompat.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models).
			WithProfile(providerprofile.Litellm()), nil
	},
	"cloudflare-workers-ai": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return openaicompat.NewCloudflare(
			build.entry.ID, build.entry.BaseURL, build.entry.Models, build.apiKey, build.cloudflareUsage, build.discoveryClient,
		), nil
	},
	"cerebras": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return openaicompat.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models).
			WithProfile(providerprofile.Cerebras()), nil
	},
	"scaleway": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return openaicompat.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models).
			WithProfile(providerprofile.Scaleway()), nil
	},
	"mistral": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return openaicompat.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models).
			WithProfile(providerprofile.Mistral()), nil
	},
	"doubleword": func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return openaicompat.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models).
			WithProfile(providerprofile.Doubleword()), nil
	},
}

var driverFactories = catalogruntime.NewFactorySet(driverConstructors,
	func(_ context.Context, build providerBuild) (modelcall.Provider, error) {
		return openaicompat.New(build.entry.ID, build.entry.BaseURL, build.apiKey, build.entry.Models), nil
	},
)

func newProviderForEntry(ctx context.Context, entry CatalogEntry, apiKey string, retry providerretry.ProviderHTTPRetry, usage *openaicompat.CloudflareUsageCache, discoveryClient *http.Client, localRuntime *nativegenprovider.Runtime) (modelcall.Provider, error) {
	p, err := newDriverForEntry(ctx, providerBuild{localRuntime: localRuntime, cloudflareUsage: usage, discoveryClient: discoveryClient, entry: entry, apiKey: apiKey})
	if err != nil {
		return nil, err
	}
	return attachHTTPRetry(p, retry), nil
}

// newDriverForEntry builds the driver that shapes an entry's request body.
// Dispatch and offline rendering both start here, so a rendered request is
// the body dispatch sends.
func newDriverForEntry(ctx context.Context, build providerBuild) (modelcall.Provider, error) {
	entry := build.entry
	build.resolved = ResolveProvider(entry, build.apiKey)
	p, err := driverFactories.Build(ctx, entry.Kind, build)
	if err != nil {
		return nil, err
	}
	if err := configureReasoningWire(p, entry.ReasoningWire); err != nil {
		return nil, fmt.Errorf("provider %q: %w", entry.ID, err)
	}
	return attachToolCallRejections(attachPromptCache(p, entry.PromptCache), entry.ToolCallRejections), nil
}

// attachToolCallRejections gives drivers whose parser drops calls the kind's
// declared rejection grammars.
func attachToolCallRejections(p modelcall.Provider, policy providerprofile.ToolCallRejectionPolicy) modelcall.Provider {
	if policy.IsZero() {
		return p
	}
	if t, ok := p.(*ollamaprovider.Provider); ok {
		return t.WithToolCallRejections(policy)
	}
	return p
}

// attachPromptCache gives a driver its provider kind's prompt-cache policy.
func attachPromptCache(p modelcall.Provider, policy providerprofile.PromptCachePolicy) modelcall.Provider {
	switch t := p.(type) {
	case *openaicompat.Provider:
		return t.WithPromptCache(policy)
	case *anthropicprovider.Provider:
		return t.WithPromptCache(policy)
	case *ollamaprovider.Provider:
		return t.WithPromptCache(policy)
	case *bedrockprovider.Provider:
		return t.WithPromptCache(policy)
	case *vertexexpressprovider.Provider:
		return t.WithPromptCache(policy)
	case *openaicompat.CloudflareProvider:
		return t.WithPromptCache(policy)
	default:
		return p
	}
}

func attachHTTPRetry(p modelcall.Provider, policy providerretry.ProviderHTTPRetry) modelcall.Provider {
	if policy.IsZero() {
		return p
	}
	switch t := p.(type) {
	case *openaicompat.Provider:
		return t.WithHTTPRetry(policy)
	case *anthropicprovider.Provider:
		return t.WithHTTPRetry(policy)
	case *ollamaprovider.Provider:
		return t.WithHTTPRetry(policy)
	case *bedrockprovider.Provider:
		return t.WithHTTPRetry(policy)
	case *vertexexpressprovider.Provider:
		return t.WithHTTPRetry(policy)
	case *openaicompat.CloudflareProvider:
		return t.WithHTTPRetry(policy)
	default:
		return p
	}
}

// OpenRouterRankingHeaders are optional OpenRouter request headers for app attribution.
func OpenRouterRankingHeaders() map[string]string {
	return map[string]string{
		"HTTP-Referer":       "https://paintedwolf.ai/",
		"X-OpenRouter-Title": "Painted Wolf Code",
	}
}

// LocalReasoningWire preserves an explicit device choice without pinning kind defaults.
func (e CatalogEntry) LocalReasoningWire() providerprofile.ReasoningWireStyle {
	if e.ReasoningWireOverride {
		return e.ReasoningWire
	}
	return ""
}

func configureReasoningWire(p modelcall.Provider, style providerprofile.ReasoningWireStyle) error {
	if err := style.Validate(); err != nil || style == "" {
		return err
	}
	switch typed := p.(type) {
	case *openaicompat.Provider:
		typed.WithReasoningWire(style)
	case *openaicompat.CloudflareProvider:
		typed.WithReasoningWire(style)
	default:
		return fmt.Errorf("reasoning_wire is only supported by chat-completions transports")
	}
	return nil
}
