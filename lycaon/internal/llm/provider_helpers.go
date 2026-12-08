package llm

import (
	"fmt"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	anthropicprovider "github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	bedrockprovider "github.com/lycaon/lycaon/internal/llm/providers/bedrock"
	ollamaprovider "github.com/lycaon/lycaon/internal/llm/providers/ollama"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	vertexexpressprovider "github.com/lycaon/lycaon/internal/llm/providers/vertexexpress"
	"net/url"

	"runtime"
	"strings"
)

// EndpointStyle describes the provider-specific meaning of base_url.
type EndpointStyle string

const (
	EndpointStyleURL     EndpointStyle = "url"
	EndpointStyleRegion  EndpointStyle = "region"
	EndpointStyleDerived EndpointStyle = "derived"
)

// Normalize applies the catalog default.
func (s EndpointStyle) Normalize() EndpointStyle {
	if s == "" {
		return EndpointStyleURL
	}
	return s
}

// Validate rejects unsupported catalog values.
func (s EndpointStyle) Validate() bool {
	switch s.Normalize() {
	case EndpointStyleURL, EndpointStyleRegion, EndpointStyleDerived:
		return true
	default:
		return false
	}
}

// hydrateProviderModels merges live-discovered model metadata into a provider
// instance so request controls (thinking, context) match List() output.
func hydrateProviderModels(p modelcall.Provider, effective []modelinfo.Entry) modelcall.Provider {
	if lp, ok := p.(*loggingProvider); ok {
		next := *lp
		next.inner = hydrateProviderModels(lp.inner, effective)
		return &next
	}
	if op, ok := p.(*openaicompat.Provider); ok {
		return op.WithEffectiveModels(effective)
	}
	if ap, ok := p.(*anthropicprovider.Provider); ok {
		return ap.WithEffectiveModels(effective)
	}
	if op, ok := p.(*ollamaprovider.Provider); ok {
		return op.WithEffectiveModels(effective)
	}
	if bp, ok := p.(*bedrockprovider.Provider); ok {
		return bp.WithEffectiveModels(effective)
	}
	if vp, ok := p.(*vertexexpressprovider.Provider); ok {
		return vp.WithEffectiveModels(effective)
	}
	if cf, ok := p.(*openaicompat.CloudflareProvider); ok {
		return cf.WithEffectiveModels(effective)
	}
	return p
}

type ProviderInUseError struct {
	ProviderID string
	Scopes     []string
}

type ProviderNotFoundError struct{ ProviderID string }

func (e *ProviderNotFoundError) Error() string {
	return fmt.Sprintf("provider %q not found", e.ProviderID)
}

func (e *ProviderInUseError) Error() string {
	return fmt.Sprintf("provider %q is assigned in %s", e.ProviderID, strings.Join(e.Scopes, ", "))
}

func policyReferencesProvider(policy ModelPolicy, providerID string) bool {
	if policy.Coordinator.ProviderID == providerID || policy.Lite.ProviderID == providerID {
		return true
	}
	for _, ref := range policy.AgentPool.Models {
		if ref.ProviderID == providerID {
			return true
		}
	}
	return false
}

// ProviderReferenceScopes returns known policy layers using an instance.
func (s *PolicyStore) ProviderReferenceScopes(providerID string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var scopes []string
	if policyReferencesProvider(s.bundled, providerID) {
		scopes = append(scopes, "bundled policy")
	}
	if s.global != nil && policyReferencesProvider(*s.global, providerID) {
		scopes = append(scopes, "global policy")
	}
	for projectDir, policy := range s.projectCache {
		if policyReferencesProvider(policy, providerID) {
			scopes = append(scopes, "project "+projectDir)
		}
	}
	return scopes
}

// Platform tokens are shared by provider configuration and the wire contract.
const (
	PlatformmacOS   = "macos"
	PlatformWindows = "windows"
	PlatformLinux   = "linux"
)

// hostProductPlatform maps runtime.GOOS to a product platform token.
var hostProductPlatform = defaultHostProductPlatform

func defaultHostProductPlatform() string {
	switch runtime.GOOS {
	case "darwin":
		return PlatformmacOS
	case "windows":
		return PlatformWindows
	case "linux":
		return PlatformLinux
	default:
		return runtime.GOOS
	}
}

// HostProductPlatform returns the sidecar host's product platform token.
func HostProductPlatform() string {
	return hostProductPlatform()
}

// PlatformsSupported treats an empty list as unrestricted.
func PlatformsSupported(platforms []string, host string) bool {
	if len(platforms) == 0 {
		return true
	}
	host = strings.TrimSpace(host)
	for _, p := range platforms {
		if strings.TrimSpace(p) == host {
			return true
		}
	}
	return false
}

// PlatformsSupportedHere checks the current host.
func PlatformsSupportedHere(platforms []string) bool {
	return PlatformsSupported(platforms, HostProductPlatform())
}

// ValidateProviderProtocolBase checks a configured endpoint against the form
// the kind declares.
func ValidateProviderProtocolBase(kind, raw string) error {
	spec, exists := providerkind.Lookup(kind)
	if !exists {
		return fmt.Errorf("%q is not a declared provider kind", strings.TrimSpace(kind))
	}
	if spec.BundledRuntime() && strings.TrimSpace(raw) != "" {
		return fmt.Errorf("native generation does not accept a network endpoint")
	}
	if spec.ChatBaseURL != providerkind.ChatBaseURLResourceRootOpenAIV1 {
		return nil
	}
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	if strings.Trim(parsed.Path, "/") != "" {
		return fmt.Errorf("%s endpoint must be a resource root without a path", spec.Name)
	}
	return nil
}

// chatBaseURL is the chat endpoint the entry's kind derives from its endpoint.
func chatBaseURL(entry CatalogEntry) string {
	spec, _ := providerkind.Lookup(entry.Kind)
	return spec.ChatBase(entry.BaseURL)
}
