package llm

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/llm/providers/nativegen"
)

const IncludedProviderID = "nativegen"
const IncludedProviderLabel = "Painted Wolf Code (local model)"

var ErrCannotRemoveIncludedProvider = errors.New("included provider cannot be removed")

func IsIncludedProvider(id string) bool {
	kind, ok := providerkind.Lookup(strings.TrimSpace(id))
	return ok && kind.BundledRuntime()
}

// IncludedProviderEntry describes the bundled transport; discovery supplies capacity.
func IncludedProviderEntry() ProviderEntry {
	requiresKey := false
	return ProviderEntry{
		ID: IncludedProviderID, Kind: IncludedProviderID, Label: IncludedProviderLabel,
		EndpointStyle: EndpointStyleDerived, RequiresAPIKey: &requiresKey,
		LocalFree: true, Platforms: []string{string(hostos.CatalogMacOS), string(hostos.CatalogLinux)},
	}
}

func isBundledLocalModel(providerID, modelID string) bool {
	kind, ok := providerkind.Lookup(providerID)
	return ok && kind.BundledRuntime() && nativegen.KnownModel(modelID)
}

func (r *registryDiscovery) IncludedModel(ctx context.Context) string {
	if r == nil {
		return ""
	}
	result, refresh := r.modelSnapshot(ctx, IncludedProviderID)
	refresh()
	for _, model := range result.Models {
		if nativegen.KnownModel(model.ID) {
			return model.ID
		}
	}
	return ""
}
