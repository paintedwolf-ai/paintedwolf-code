package orchestration

import (
	"context"
	"github.com/lycaon/lycaon/internal/agentdef"
	"maps"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/extpacks"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestLoadWorkflowManifestErrors(t *testing.T) {
	stock := extpackstest.StockCatalog(t)
	if _, err := LoadWorkflowManifest(stock, "", ""); err == nil {
		t.Fatal("expected error for empty id")
	}
	// A nil catalog is never "load everything" — it is a hard error.
	if _, err := LoadWorkflowManifest(nil, "plan", "1.0.0"); err == nil {
		t.Fatal("expected nil-catalog error")
	}
	if _, err := LoadWorkflowManifest(stock, "missing", "1.0.0"); err == nil {
		t.Fatal("expected not found error")
	}
	// The version must match the manifest body, not just the id.
	if _, err := LoadWorkflowManifest(stock, "plan", "9.9.9"); err == nil {
		t.Fatal("expected version mismatch to miss")
	}
}

// A disabled workflow unit has no captured bytes, so its manifest is gone from
// the orchestrator's view too — there is no directory left to find it in.
func TestLoadWorkflowManifestHonoursDisable(t *testing.T) {
	content, err := extpacks.DiscoverStockContent()
	testutil.FailErr(t, "DiscoverStockContent", err)
	desired := extpacks.EmptyDesired()
	desired.Disabled = []string{"workflows/bugbash"}
	reduced := extpacks.Resolve(t.Context(), extpacks.ResolveInput{Packs: content, Desired: desired})
	if _, err := LoadWorkflowManifest(reduced, "bugbash", "1.1.1"); err == nil {
		t.Fatal("disabled workflow unit must not resolve")
	}
}

func TestTopologyLookupEmpty(t *testing.T) {
	stock := extpackstest.StockCatalog(t)
	if _, err := TopologySpecForID(nil, "default-pipeline"); err == nil {
		t.Fatal("nil catalog must fail closed")
	}
	if _, err := TopologySpecForID(stock, ""); err == nil {
		t.Fatal("empty topology id must fail")
	}
	if _, err := TopologySpecForID(stock, "does-not-exist"); err == nil {
		t.Fatal("unknown topology must fail")
	}
}

func TestValidateAgentToolProfiles(t *testing.T) {
	reg := agentRegistryFixture(t)
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load shipped tool profiles", err)
	if err := ValidateAgentToolProfiles(reg, profiles); err != nil {
		testutil.FailErr(t, "ValidateAgentToolProfiles failed", err)
	}
	reg.Register(agentdef.Profile{ID: "broken", ToolProfile: "missing-profile"})
	if err := ValidateAgentToolProfiles(reg, profiles); err == nil {
		t.Fatal("expected missing tool profile error")
	}
	if err := ValidateAgentToolProfiles(nil, profiles); err == nil {
		t.Fatal("expected nil registry error")
	}
}

func TestOrchestratorStatusCancelAndRunErrors(t *testing.T) {
	ctx := context.Background()
	var nilOrch *OrchestratorImpl
	if _, err := nilOrch.Run(ctx, RunRequest{}); err == nil {
		t.Fatal("expected nil orchestrator error")
	}

	reg := agentRegistryFixture(t)
	orch := NewOrchestratorImpl(OrchestratorDeps{Agents: reg})
	if _, err := orch.Run(ctx, RunRequest{}); err == nil {
		t.Fatal("expected missing topology/workflow error")
	}
	if _, err := orch.Run(ctx, RunRequest{
		WorkflowID: "default-pipeline",
	}); err == nil {
		t.Fatal("expected missing catalog resolver error")
	}

	stock := extpackstest.StockCatalog(t)
	orch = NewOrchestratorImpl(OrchestratorDeps{
		Agents:  reg,
		Catalog: func() (*extpacks.EffectiveCatalog, error) { return stock, nil },
	})
	if _, err := orch.Run(ctx, RunRequest{
		WorkflowID: "does-not-exist",
		SessionID:  "sess",
	}); err == nil {
		t.Fatal("expected missing workflow error")
	}
	if _, err := orch.Run(ctx, RunRequest{
		Topology: TopologySpec{Pattern: "unknown"},
	}); err == nil {
		t.Fatal("expected unimplemented pattern error")
	}
	if _, err := orch.Status(ctx, "missing"); err == nil {
		t.Fatal("expected status not found error")
	}
}

func TestValidateTopologyProfilesAllPatterns(t *testing.T) {
	reg := agentRegistryFixture(t)
	orch := NewOrchestratorImpl(OrchestratorDeps{Agents: reg})

	spec := &TopologySpec{
		Supervisor: &SupervisorSpec{ProfileIDs: []string{"coordinator", "implementer"}},
	}
	if err := orch.validateTopologyProfiles(spec); err != nil {
		testutil.FailErr(t, "orch.validateTopologyProfiles failed", err)
	}
	spec = &TopologySpec{Pack: &PackSpec{ProfileID: "implementer"}}
	if err := orch.validateTopologyProfiles(spec); err != nil {
		testutil.FailErr(t, "orch.validateTopologyProfiles failed", err)
	}
	spec = &TopologySpec{
		Pipeline: &PipelineSpec{
			Stages: []PipelineStage{{Name: "x", AgentProfile: "missing"}},
		},
	}
	if err := orch.validateTopologyProfiles(spec); err == nil {
		t.Fatal("expected missing profile error")
	}
	nilOrch := NewOrchestratorImpl(OrchestratorDeps{})
	if err := nilOrch.validateTopologyProfiles(spec); err == nil {
		t.Fatal("expected registry not configured error")
	}
}

// loadDefaultPipelineStages reads the bundled default-pipeline.yaml topology — the
// single source of truth for the research → closeout sequence — so tests exercise
// the same stages production loads rather than a parallel Go literal.
func loadDefaultPipelineStages(t *testing.T) []PipelineStage {
	t.Helper()
	spec, err := LoadTopologyFromFile(extpacks.Bundled(config.PlatformFlows.Join("_topologies", "default-pipeline.yaml")))
	testutil.FailErr(t, "LoadTopologyFromFile failed", err)
	if spec.Pipeline == nil {
		t.Fatal("default-pipeline.yaml missing pipeline stages")
	}
	return spec.Pipeline.Stages
}

func TestSetupPipelineBatchBranches(t *testing.T) {
	ctx := context.Background()
	workers := NewMemoryTopologyWorkers()
	orch := NewOrchestratorImpl(OrchestratorDeps{
		Workers: workers,
		Agents:  agentRegistryFixture(t),
	})
	allStages := loadDefaultPipelineStages(t)
	stages := allStages[:1]
	projectDir := t.TempDir()

	seeded, seededUnits, err := workers.CreateBatch(ctx, TopologyBatch{
		SessionID:     "sess-dep",
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: projectDir,
		Task:          "seed",
		WorkflowRunID: "wf-seed",
	}, []TopologyUnit{{ID: "unit-research", WorkID: "research", AgentType: ProfileRepoResearcher, Status: api.LegStatusPending}})
	testutil.FailErr(t, "seed batch", err)

	state := &runState{stageUnits: make(map[string]string), completed: make(map[string]bool), outputs: make(map[string]string), workflowRunID: "wf-seed"}
	batchID, err := orch.ensurePipelineBatch(ctx, RunRequest{
		Input: map[string]any{"batch_id": seeded.ID},
	}, "", "sess-dep", projectDir, stages, state)
	testutil.FailErr(t, "orch.ensurePipelineBatch failed", err)
	if batchID != seeded.ID {
		t.Fatalf("batch_id = %q want %q", batchID, seeded.ID)
	}
	if state.stageUnits["research"] != seededUnits[0].ID {
		t.Fatalf("stage units = %v", state.stageUnits)
	}
	if len(state.stageUnits) != len(stages) {
		t.Fatalf("recovered batch created extra units: %v", state.stageUnits)
	}

	state = &runState{stageUnits: make(map[string]string), completed: make(map[string]bool), outputs: make(map[string]string)}
	_, err = orch.ensurePipelineBatch(ctx, RunRequest{}, "", "sess-dep", projectDir, allStages, state)
	if err == nil {
		t.Fatal("expected unit count mismatch error for existing batch")
	}

	// Found by its session alone, the same batch keeps its unit and gains the missing ones once.
	var units map[string]string
	for range 2 {
		state = &runState{stageUnits: make(map[string]string), completed: make(map[string]bool), outputs: make(map[string]string)}
		batchID, err = orch.ensurePipelineBatch(ctx, RunRequest{
			Input: map[string]any{"project_id": testdbseed.DefaultProjectID, "project_dir": projectDir},
		}, "", "sess-dep", projectDir, allStages, state)
		testutil.FailErr(t, "recover the batch by session", err)
		if batchID != seeded.ID || state.stageUnits["research"] != seededUnits[0].ID || len(state.stageUnits) != len(allStages) {
			t.Fatalf("recovered batch = %q units = %v, want %q with the seeded unit and %d stages", batchID, state.stageUnits, seeded.ID, len(allStages))
		}
		if units != nil && !maps.Equal(units, state.stageUnits) {
			t.Fatalf("units changed between recoveries: %v, then %v", units, state.stageUnits)
		}
		units = state.stageUnits
	}

	state = &runState{stageUnits: make(map[string]string), completed: make(map[string]bool), outputs: make(map[string]string)}
	batchID, err = orch.ensurePipelineBatch(ctx, RunRequest{
		Topology: TopologySpec{Task: "new"},
		Input:    map[string]any{"project_id": testdbseed.DefaultProjectID, "project_dir": projectDir},
	}, "", "sess-new", projectDir, stages, state)
	testutil.FailErr(t, "orch.setupPipelineBatch failed", err)
	if batchID == "" || len(state.stageUnits) != 1 {
		t.Fatalf("created batch = %q units = %v", batchID, state.stageUnits)
	}
}

func TestPipelineProjectDirAndMapHelpers(t *testing.T) {
	if _, err := pipelineProjectDir(RunRequest{}); err == nil {
		t.Fatal("expected missing project_dir error")
	}
	if dir, err := pipelineProjectDir(RunRequest{Input: map[string]any{"project_dir": " /tmp/x "}}); err != nil || dir != "/tmp/x" {
		t.Fatalf("dir = %q err = %v", dir, err)
	}
	if copyStringMap(nil) != nil {
		t.Fatal("expected nil copy")
	}
	out := copyStringMap(map[string]string{"a": "b"})
	if out["a"] != "b" {
		t.Fatal(out)
	}
}

func TestValidateGateAgentsBundled(t *testing.T) {
	if err := ValidateGateAgents(nil); err == nil {
		t.Fatal("expected nil registry error")
	}
	reg := NewMemoryAgentRegistry()
	if err := LoadRequiredAgentRegistry(context.Background(), reg); err != nil {
		testutil.FailErr(t, "LoadRequiredAgentRegistry failed", err)
	}
	if err := ValidateGateAgents(reg); err != nil {
		testutil.FailErr(t, "ValidateGateAgents failed", err)
	}
}

func TestLoadTopologyCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	orch := NewOrchestratorImpl(OrchestratorDeps{Agents: agentRegistryFixture(t)})
	pipeline := extpacks.Bundled(config.PlatformFlows.Join("_topologies", "default-pipeline.yaml"))
	if _, err := orch.LoadTopology(ctx, pipeline); err == nil {
		t.Fatal("expected canceled context error")
	}
}

func TestWorkflowContextFromInputPartial(t *testing.T) {
	if workflowContextFromInput(RunRequest{}) != nil {
		t.Fatal("expected nil")
	}
	wf := workflowContextFromInput(RunRequest{Input: map[string]any{
		"workflow_run_id": "run-1",
		"workflow_id":     "default-pipeline",
	}})
	if wf == nil || wf.runID != "run-1" || wf.id != "default-pipeline" {
		t.Fatalf("wf = %+v", wf)
	}
}
