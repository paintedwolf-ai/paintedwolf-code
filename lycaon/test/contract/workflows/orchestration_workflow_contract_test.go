package contract

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/orchestration"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/workflowfixture"
)

func TestProductCatalogDemoSKUs(t *testing.T) {
	t.Parallel()
	resolver := workflowcatalog.Resolver{}
	summaries, err := resolver.ListResolved(context.Background(), "", "")
	contractcheck.FailErr(t, "resolver.ListResolved failed", err)

	want := map[string]string{
		"plan":            "/plan",
		"security-survey": "/security-survey",
		"recon-pack":      "/recon",
		"bugbash":         "/bugbash",
		"options":         "/options",
	}
	seen := map[string]bool{}
	for _, row := range summaries {
		trigger, ok := want[row.ID]
		if !ok {
			continue
		}
		seen[row.ID] = true
		if row.Trigger != trigger {
			t.Fatalf("%s trigger = %q want %q", row.ID, row.Trigger, trigger)
		}
	}
	for id := range want {
		if !seen[id] {
			t.Fatalf("product catalog missing demo SKU %q", id)
		}
	}

	manifests, err := workflowfixture.LoadMergedWorkflowCatalog(t)
	contractcheck.FailErr(t, "loadMergedWorkflowCatalog failed", err)
	reg := workflowdef.NewRegistry(manifests)
	for trigger, wantID := range map[string]string{
		"/plan":            "plan",
		"/security-survey": "security-survey",
		"/recon":           "recon-pack",
		"/bugbash":         "bugbash",
		"/options":         "options",
	} {
		match, ok := reg.FindTriggerMatch(trigger)
		if !ok {
			t.Fatalf("FindTriggerMatch(%q) not found", trigger)
		}
		if match.Manifest.ID != wantID {
			t.Fatalf("FindTriggerMatch(%q) manifest = %q want %q", trigger, match.Manifest.ID, wantID)
		}
	}
}

// The loader skips this comparison when the registry file does not load.
func TestAmbientWorkflowMatchesTheRegistry(t *testing.T) {
	t.Parallel()
	manifests, err := workflowfixture.LoadMergedWorkflowCatalog(t)
	contractcheck.FailErr(t, "loadMergedWorkflowCatalog failed", err)
	ref, err := workflowdef.LoadRegistryConfig(extpacks.Bundled(config.PlatformFlows))
	contractcheck.FailErr(t, "load bundled workflow registry", err)
	if err := workflowdef.ValidateAmbientAttachBijection(manifests, ref); err != nil {
		t.Error(err)
	}
}

func TestOrchestratorImplRegistered(t *testing.T) {
	t.Parallel()
	agents := orchestration.NewMemoryAgentRegistry()
	contractcheck.FailErr(t, "LoadRequiredAgentRegistry", orchestration.LoadRequiredAgentRegistry(context.Background(), agents))
	orch := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
		Agents:  agents,
		Catalog: extpacks.CatalogForConsumers,
	})
	if orch == nil {
		t.Fatal("NewOrchestratorImpl returned nil")
	}
	spec, err := orch.LoadTopology(context.Background(), extpacks.Bundled(config.PlatformFlows.Join("_topologies", "default-pipeline.yaml")))
	contractcheck.FailErr(t, "orch.LoadTopology failed", err)
	if spec.Pattern != orchestration.TopologyPipeline {
		t.Fatalf("pattern = %q", spec.Pattern)
	}
}
