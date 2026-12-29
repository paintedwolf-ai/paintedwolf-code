package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/discovery"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/modelfeed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestOpenRouterEmptyVsMissingSupportedParametersThroughCoordinatorAssignment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"data": [
				{
					"id": "vendor/empty-params",
					"context_length": 32768,
					"architecture": {
						"input_modalities": [],
						"output_modalities": ["text"]
					},
					"supported_parameters": []
				},
				{
					"id": "vendor/missing-params",
					"context_length": 32768,
					"architecture": {
						"output_modalities": ["text"]
					}
				},
				{
					"id": "vendor/no-tools-param",
					"context_length": 32768,
					"architecture": {
						"input_modalities": ["text"],
						"output_modalities": ["text"]
					},
					"supported_parameters": ["temperature", "max_tokens"]
				}
			]
		}`))
	}))
	defer srv.Close()

	discovered, err := discovery.FromProfile(context.Background(), srv.URL, "test-key", srv.Client(), discovery.OpenRouterProfile())
	testutil.FailErr(t, "discovery.FromProfile failed", err)

	merged := mergeAssignableModels("openrouter", nil, discovered, nil, nil, modelfeed.StatusUnavailable, false)
	byID := make(map[string]modelinfo.Entry, len(merged.Models))
	for _, m := range merged.Models {
		byID[m.ID] = m
	}

	emptyEntry, ok := byID["vendor/empty-params"]
	if !ok {
		t.Fatalf("missing vendor/empty-params in merged models: %+v", merged.Models)
	}
	if emptyEntry.EffectiveCapabilities().Tools.State != modelinfo.CapabilityUnsupported {
		t.Fatalf("empty supported_parameters tools = %+v, want unsupported", emptyEntry.EffectiveCapabilities().Tools)
	}
	if emptyEntry.EffectiveCapabilities().Vision.State != modelinfo.CapabilityUnsupported {
		t.Fatalf("empty input_modalities vision = %+v, want unsupported", emptyEntry.EffectiveCapabilities().Vision)
	}
	emptyRole := ModelRoleEligibility("openrouter", emptyEntry, PolicySlotCoordinator, RoleExclusions{})
	if emptyRole.Selectable || emptyRole.State != "incompatible" || emptyRole.Code != "tools_unsupported" {
		t.Fatalf("empty supported_parameters coordinator eligibility = %+v, want incompatible/tools_unsupported", emptyRole)
	}

	missingEntry, ok := byID["vendor/missing-params"]
	if !ok {
		t.Fatalf("missing vendor/missing-params in merged models: %+v", merged.Models)
	}
	if missingEntry.EffectiveCapabilities().Tools.State != modelinfo.CapabilityUnknown {
		t.Fatalf("missing supported_parameters tools = %+v, want unknown", missingEntry.EffectiveCapabilities().Tools)
	}
	missingRole := ModelRoleEligibility("openrouter", missingEntry, PolicySlotCoordinator, RoleExclusions{})
	if !missingRole.Selectable || missingRole.State != "unverified" || missingRole.Code != "tools_unknown" {
		t.Fatalf("missing supported_parameters coordinator eligibility = %+v, want unverified/selectable/tools_unknown", missingRole)
	}

	noToolsEntry, ok := byID["vendor/no-tools-param"]
	if !ok {
		t.Fatalf("missing vendor/no-tools-param in merged models: %+v", merged.Models)
	}
	if noToolsEntry.EffectiveCapabilities().Tools.State != modelinfo.CapabilityUnsupported {
		t.Fatalf("no-tools supported_parameters tools = %+v, want unsupported", noToolsEntry.EffectiveCapabilities().Tools)
	}
	noToolsRole := ModelRoleEligibility("openrouter", noToolsEntry, PolicySlotCoordinator, RoleExclusions{})
	if noToolsRole.Selectable || noToolsRole.State != "incompatible" || noToolsRole.Code != "tools_unsupported" {
		t.Fatalf("no-tools supported_parameters coordinator eligibility = %+v, want incompatible/tools_unsupported", noToolsRole)
	}
}
