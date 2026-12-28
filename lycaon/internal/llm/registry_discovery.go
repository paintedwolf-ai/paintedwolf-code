package llm

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/discovery"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
)

// discoverModels lists one provider configuration's models.
type discoverModels func(ctx context.Context, providerID string, profile providerprofile.Profile, baseURL, apiKey string) ([]modelinfo.Entry, error)

func (r *registryCore) discoverModelsFresh(ctx context.Context, providerID string, profile providerprofile.Profile, baseURL, apiKey string) ([]modelinfo.Entry, error) {
	key := discoveryCacheKey(providerID, profile, baseURL, apiKey)
	return r.discovery.Load(ctx, key, func(ctx context.Context) ([]modelinfo.Entry, error) {
		return r.fetchProviderModels(ctx, profile, baseURL, apiKey)
	})
}

// discoverModelsCurrent waits for a listing only when none exists for this
// configuration; a stale listing is served while one refresh runs detached.
func (r *registryCore) discoverModelsCurrent(ctx context.Context, providerID string, profile providerprofile.Profile, baseURL, apiKey string) ([]modelinfo.Entry, error) {
	key := discoveryCacheKey(providerID, profile, baseURL, apiKey)
	models, present, fresh, lastErr := r.discovery.Snapshot(key)
	if !present {
		return r.discoverModelsFresh(ctx, providerID, profile, baseURL, apiKey)
	}
	if !fresh {
		r.discovery.Refresh(ctx, key, func(ctx context.Context) ([]modelinfo.Entry, error) {
			return r.fetchProviderModels(ctx, profile, baseURL, apiKey)
		})
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return models, nil
}

func (r *registryCore) fetchProviderModels(ctx context.Context, profile providerprofile.Profile, baseURL, apiKey string) ([]modelinfo.Entry, error) {
	if profile.Discovery == providerprofile.DiscoveryNativeGeneration {
		return r.localRuntime.DiscoverModels(ctx)
	}
	return fetchDiscoveredModels(ctx, r.discoveryClient, profile, baseURL, apiKey)
}

func fetchDiscoveredModels(ctx context.Context, client *http.Client, profile providerprofile.Profile, baseURL, apiKey string) ([]modelinfo.Entry, error) {
	var discovered []modelinfo.Entry
	var err error
	switch profile.Discovery {
	case providerprofile.DiscoveryNone:
		return nil, nil
	case providerprofile.DiscoveryNativeGeneration:
		return nil, fmt.Errorf("native generation discovery requires the host runtime")
	case providerprofile.DiscoveryConfigured:
		probeCtx, cancel := context.WithTimeout(ctx, discoverModelsTimeout)
		discovered, err = discovery.FromProfile(probeCtx, baseURL, apiKey, client, profile.DiscoveryProfile)
		cancel()
	case providerprofile.DiscoveryFireworks:
		fwCtx, fwCancel := context.WithTimeout(ctx, discovery.FireworksTimeout)
		var ids []string
		ids, err = discovery.FireworksModels(fwCtx, baseURL, apiKey, client)
		fwCancel()
		discovered = modelinfo.EntriesFromIDs(ids)
	case providerprofile.DiscoveryCloudflareWorkersAI:
		accountID, acctErr := openaicompat.CloudflareAccountIDFromBaseURL(baseURL)
		if acctErr != nil {
			err = acctErr
			break
		}
		cfCtx, cfCancel := context.WithTimeout(ctx, discovery.CloudflareTimeout)
		var ids []string
		ids, err = discovery.CloudflareModels(cfCtx, accountID, apiKey, client)
		cfCancel()
		discovered = modelinfo.EntriesFromIDs(ids)
	case providerprofile.DiscoveryGemini:
		probeCtx, cancel := context.WithTimeout(ctx, discoverModelsTimeout)
		discovered, err = discovery.GeminiModels(probeCtx, baseURL, apiKey, client)
		cancel()
	case providerprofile.DiscoveryVertexExpress:
		probeCtx, cancel := context.WithTimeout(ctx, discoverModelsTimeout)
		discovered, err = discovery.GeminiModels(probeCtx, discovery.VertexExpressBaseURL, apiKey, client)
		cancel()
	case providerprofile.DiscoveryAnthropic:
		probeCtx, cancel := context.WithTimeout(ctx, discoverModelsTimeout)
		discovered, err = discovery.AnthropicModels(probeCtx, baseURL, apiKey, client)
		cancel()
	case providerprofile.DiscoveryAzure:
		probeCtx, cancel := context.WithTimeout(ctx, discoverModelsTimeout)
		discovered, err = discovery.AzureModels(probeCtx, baseURL, client)
		cancel()
	case providerprofile.DiscoveryOllama:
		probeCtx, cancel := context.WithTimeout(ctx, discoverModelsTimeout)
		discovered, err = discovery.OllamaModels(probeCtx, baseURL, apiKey, client)
		cancel()
	case providerprofile.DiscoveryLMStudio:
		probeCtx, cancel := context.WithTimeout(ctx, discoverModelsTimeout)
		discovered, err = discovery.LMStudioModels(probeCtx, baseURL, apiKey, client)
		cancel()
	case providerprofile.DiscoveryOMLX:
		probeCtx, cancel := context.WithTimeout(ctx, discoverModelsTimeout)
		discovered, err = discovery.OMLXModels(probeCtx, baseURL, apiKey, client)
		cancel()
	case providerprofile.DiscoveryLiteLLM:
		probeCtx, cancel := context.WithTimeout(ctx, discoverModelsTimeout)
		discovered, err = discovery.LiteLLMModels(probeCtx, baseURL, apiKey, client)
		cancel()
	case providerprofile.DiscoveryBedrock:
		brCtx, brCancel := context.WithTimeout(ctx, discovery.BedrockTimeout)
		discovered, err = discovery.BedrockModels(brCtx, baseURL, apiKey)
		brCancel()
	case providerprofile.DiscoveryVertex:
		vxCtx, vxCancel := context.WithTimeout(ctx, discovery.VertexTimeout)
		discovered, err = discovery.VertexModels(vxCtx, client)
		vxCancel()
	default:
		return nil, fmt.Errorf("unsupported discovery strategy %q", profile.Discovery)
	}
	if err != nil {
		return nil, err
	}
	return discovered, nil
}

func discoveryCacheKey(providerID string, profile providerprofile.Profile, baseURL, apiKey string) string {
	credentialDigest := sha256.Sum256([]byte(apiKey))
	return fmt.Sprintf("%s\x00%s\x00%s\x00%x", providerID, profile.Discovery, baseURL, credentialDigest)
}

// lastingDiscovery: the host runtime's listing, or its failure, changes only
// when an install, selection, load or repair invalidates it, so it does not
// expire.
func lastingDiscovery(key string) bool {
	fields := strings.SplitN(key, "\x00", 3)
	return len(fields) > 1 && providerprofile.DiscoveryStrategy(fields[1]) == providerprofile.DiscoveryNativeGeneration
}
