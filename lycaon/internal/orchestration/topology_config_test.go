package orchestration

import (
	"context"
	"fmt"
	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/extpacks"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

func bundledTopologyPath(t *testing.T, name string) extpacks.Source {
	t.Helper()
	return extpacks.Bundled(config.PlatformFlows.Join("_topologies", name))
}

func TestLoadDefaultPipelineTopology(t *testing.T) {
	spec, err := LoadTopologyFromFile(bundledTopologyPath(t, "default-pipeline.yaml"))
	testutil.FailErr(t, "LoadTopologyFromFile failed", err)
	if spec.Pipeline == nil || len(spec.Pipeline.Stages) != 6 {
		t.Fatalf("stages = %d want 6", len(spec.Pipeline.Stages))
	}
	wantProfiles := map[string]string{
		"research":  "repo-researcher",
		"plan":      "coordinator",
		"implement": "implementer",
		"review":    "code-reviewer",
		"test":      "implementer",
		"closeout":  "coordinator",
	}
	for _, stage := range spec.Pipeline.Stages {
		want, ok := wantProfiles[stage.Name]
		if !ok {
			t.Fatalf("unexpected stage %q", stage.Name)
		}
		if stage.AgentProfile != want {
			t.Fatalf("stage %q profile = %q want %q", stage.Name, stage.AgentProfile, want)
		}
	}
}

func TestLoadBugbashTopologyEndsWithReadOnlyTriage(t *testing.T) {
	registry, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "load workflow manifests", err)
	for _, workflow := range registry.List() {
		if workflow.ID != "bugbash" || !workflow.IsCatalogVisible() {
			continue
		}
		spec, err := LoadTopologyFromFile(bundledTopologyPath(t, workflow.Topology+".yaml"))
		testutil.FailErr(t, "load bugbash pipeline", err)
		hunt, ok := workflow.PhaseByID("hunt")
		if !ok || len(hunt.BindParallelGroup) < 2 || hunt.CompleteWhen != "parallel_stages_complete" {
			t.Fatalf("missing parallel hunt gate: %+v", hunt)
		}
		triage, ok := workflow.PhaseByID("triage")
		if !ok || triage.BindTopologyStage == "" || spec.Pipeline == nil {
			t.Fatal("triage must bind a stage on the selected pipeline")
		}
		stages := spec.Pipeline.Stages
		initial := readyPipelineStages(stages, nil)
		if len(initial) != len(hunt.BindParallelGroup) || len(stages) != len(initial)+1 {
			t.Fatalf("initial stages %v do not match the hunt group %v followed by triage", initial, hunt.BindParallelGroup)
		}
		completed := make(map[string]bool)
		for _, name := range hunt.BindParallelGroup {
			completed[name] = true
		}
		for _, stage := range initial {
			if !completed[stage.Name] {
				t.Fatalf("unbound initial hunt stage %q", stage.Name)
			}
		}
		next := readyPipelineStages(stages, completed)
		if len(next) != 1 || next[0].Name != triage.BindTopologyStage || next[0].AgentProfile != "code-reviewer" {
			t.Fatalf("after all hunts expected only read-only triage, got %v", next)
		}
		for _, name := range hunt.BindParallelGroup {
			delete(completed, name)
			if ready := readyPipelineStages(stages, completed); len(ready) != 1 || ready[0].Name != name {
				t.Fatalf("with hunt %q outstanding, ready stages = %v", name, ready)
			}
			completed[name] = true
		}
		return
	}
	t.Fatal("no current bugbash workflow")
}

func TestLoadTopologyValidatesProfiles(t *testing.T) {
	reg := loadAgentRegistryFromConfig(t)
	orch := NewOrchestratorImpl(OrchestratorDeps{Agents: reg})
	spec, err := orch.LoadTopology(context.Background(), bundledTopologyPath(t, "default-pipeline.yaml"))
	testutil.FailErr(t, "orch.LoadTopology failed", err)
	if spec.ID != "default-pipeline" {
		t.Fatalf("id = %q", spec.ID)
	}
}

func TestPipelineStageGraphOrder(t *testing.T) {
	spec, err := LoadTopologyFromFile(bundledTopologyPath(t, "default-pipeline.yaml"))
	testutil.FailErr(t, "LoadTopologyFromFile failed", err)
	order, err := pipelineDispatchOrder(spec.Pipeline.Stages)
	testutil.FailErr(t, "pipelineDispatchOrder failed", err)
	if order[0] != "research" {
		t.Fatalf("first stage = %q want research", order[0])
	}
	if order[len(order)-1] != "closeout" {
		t.Fatalf("last stage = %q want closeout", order[len(order)-1])
	}
	if !pipelineMustFollow(spec.Pipeline.Stages, "implement", "review") {
		t.Fatal("review should follow implement")
	}
	if !pipelineMustFollow(spec.Pipeline.Stages, "implement", "test") {
		t.Fatal("test should follow implement")
	}
	if !pipelineMustFollow(spec.Pipeline.Stages, "research", "plan") {
		t.Fatal("plan should follow research")
	}
	researchIdx := indexOf(order, "research")
	planIdx := indexOf(order, "plan")
	implementIdx := indexOf(order, "implement")
	if researchIdx >= planIdx || planIdx >= implementIdx {
		t.Fatalf("bad order: %v", order)
	}
}

func indexOf(items []string, target string) int {
	for i, v := range items {
		if v == target {
			return i
		}
	}
	return -1
}

func TestPipelineStageNamesUseSymbolicIDs(t *testing.T) {
	for _, tc := range []struct {
		name  string
		valid bool
	}{
		{"stage-2_review", true}, {"0", true}, {"_", true},
		{"", false}, {"Review", false}, {"stage one", false},
		{" stage", false}, {"stage/one", false}, {"stage.one", false}, {"étape", false},
	} {
		t.Run(fmt.Sprintf("%q", tc.name), func(t *testing.T) {
			directErr := validatePipelineStages([]PipelineStage{{Name: tc.name, Label: "Review"}})
			yaml := fmt.Sprintf("id: test\npattern: pipeline\npipeline:\n  stages:\n    - name: %q\n      label: Review\n      profile: path-explorer\n", tc.name)
			_, parseErr := ParseTopology([]byte(yaml))
			if (directErr == nil) != tc.valid || (parseErr == nil) != tc.valid {
				t.Fatalf("name %q valid=%v: direct=%v parsed=%v", tc.name, tc.valid, directErr, parseErr)
			}
		})
	}
}
