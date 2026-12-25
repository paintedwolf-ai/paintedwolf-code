package toolfixture

import (
	"context"
	"path/filepath"
	"sort"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func ContractToolExecutor(t *testing.T) *toolexecution.Executor {
	t.Helper()
	return ContractToolRuntime(t).Executor
}

// ContractToolRuntime composes the actual execution owners and catalog boundary.
func ContractToolRuntime(t *testing.T) *toolhost.Runtime {
	t.Helper()
	root := contractcheck.RepoRoot(t)
	configRoot := filepath.Join(root, "lycaon")
	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{ConfigRoot: configRoot, Catalog: extpackstest.StockCatalog(t)})
	contractcheck.FailErr(t, "toolhost.NewRuntime failed", err)
	applyStockToolSchemas(t, rt)
	sqlDB := contractRegistryStore(t)
	wireContractProgramServices(t, rt, sqlDB)
	hints, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "load hint registry", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	rt.Authority.ApplyGuidanceRejects(guidance.NewStaticRejectFormatter(hints))
	WireContractBlockPlane(t, rt, guidance.NewStaticRejectFormatter(hints))
	queue, tasks := workertest.OnDatabase(t, sqlDB, 2)
	registerCatalogToolsOnto(t, rt.Registry, sqlDB, queue, tasks)
	return rt
}

func applyStockToolSchemas(t *testing.T, rt *toolhost.Runtime) {
	t.Helper()
	schemas, _, err := extpacks.LoadEffectiveToolSchemas(extpackstest.StockCatalog(t))
	contractcheck.FailErr(t, "LoadEffectiveToolSchemas", err)
	rt.Executor.Metadata.SetToolSchemas(schemas)
}

func LoadBundledAgentRegistry(t *testing.T) orchestration.AgentRegistry {
	t.Helper()
	reg := orchestration.NewMemoryAgentRegistry()
	contractcheck.FailErr(t, "LoadRequiredAgentRegistry", orchestration.LoadRequiredAgentRegistry(context.Background(), reg))
	if err := orchestration.ValidateGateAgents(reg); err != nil {
		contractcheck.FailErr(t, "validate gate agent references in bundled registry", err)
	}
	return reg
}

func SortedToolNames(ctx context.Context, exec tools.ToolProfileLister, profileID string) []string {
	metas := tools.ListToolsForProfile(ctx, exec, platform.ToolFilter{ProfileID: profileID})
	names := make([]string, 0, len(metas))
	for _, meta := range metas {
		names = append(names, meta.Name)
	}
	sort.Strings(names)
	return names
}
