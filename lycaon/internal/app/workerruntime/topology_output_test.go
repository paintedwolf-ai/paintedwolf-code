package workerruntime

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/review"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func seedTopologyStageForTest(vars map[string]any, stage, output string) map[string]any {
	vars = runstate.CloneVars(vars)
	stages, _ := vars["topology_stages"].(map[string]any)
	if stages == nil {
		stages = map[string]any{}
		vars["topology_stages"] = stages
	}
	entry := map[string]any{"complete": true}
	if text := strings.TrimSpace(output); text != "" {
		entry["output"] = text
	}
	stages[stage] = entry
	return vars
}

// Entering a phase carries the output of the stage bound by the phase that
// leads into it, for every shipped manifest phase, and nothing else.
func TestEnteredTopologyOutputFollowsDeclaredBinding(t *testing.T) {
	reg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "workflowdef.RegistryFromDirs failed", err)
	for key, m := range reg.All() {
		vars := map[string]any{}
		for _, def := range m.PhaseDefs {
			if def.BindTopologyStage != "" {
				vars = seedTopologyStageForTest(vars, def.BindTopologyStage, "output of "+def.ID)
			}
		}
		for _, entered := range m.PhaseDefs {
			want := ""
			for _, def := range m.PhaseDefs {
				if def.Next == entered.ID && def.BindTopologyStage != "" && want == "" {
					want = "output of " + def.ID
				}
			}
			if got := enteredTopologyOutput(m, entered.ID, vars); got != want {
				t.Fatalf("%s entering %s: output %q want %q", key, entered.ID, got, want)
			}
		}
	}
}

func TestEnteredTopologyOutputClearsOnRevisitWithoutTextAndReadsLegacySavedRun(t *testing.T) {
	m := workflowdef.Manifest{
		ID: "revisit-output", Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", BindTopologyStage: "work", Next: "review"},
			{ID: "review"},
		},
	}

	// Visit 1 records output; phase re-entry clears it; visit 2 finishes without text.
	vars := seedTopologyStageForTest(nil, "work", "visit-1 output")
	if got := enteredTopologyOutput(m, "review", vars); got != "visit-1 output" {
		t.Fatalf("visit-1 output = %q, want visit-1 output", got)
	}
	vars = runstate.ClearTopologyStages(vars, []string{"work"})
	vars = seedTopologyStageForTest(vars, "work", "")
	if got := enteredTopologyOutput(m, "review", vars); got != "" {
		t.Fatalf("visit-2 without text leaked prior output %q", got)
	}

	// A run saved by 1.0.2 stores output in topology_stages[stage].output alongside topology_outputs.
	legacySaved := map[string]any{
		"topology_stages": map[string]any{
			"work": map[string]any{"complete": true, "output": "saved-by-1.0.2"},
		},
		"topology_outputs": map[string]any{"work": "saved-by-1.0.2"},
	}
	if got := enteredTopologyOutput(m, "review", legacySaved); got != "saved-by-1.0.2" {
		t.Fatalf("legacy 1.0.2 saved output = %q, want saved-by-1.0.2", got)
	}
}

// Every shipped topology maps to its declared pattern; other ids pass through.
func TestTopologyPatternFollowsDeclaredPattern(t *testing.T) {
	catalog, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "extpacks.CatalogForConsumers failed", err)
	seen := 0
	for _, unit := range catalog.LoadedUnitIDs() {
		id, ok := strings.CutPrefix(unit, "workflows/_topologies/")
		if !ok {
			continue
		}
		seen++
		spec, err := orchestration.TopologySpecForID(catalog, id)
		testutil.FailErr(t, "orchestration.TopologySpecForID failed", err)
		if got := topologyPattern(catalog, id); got != string(spec.Pattern) {
			t.Fatalf("%s: pattern %q want %q", id, got, spec.Pattern)
		}
	}
	if seen == 0 {
		t.Fatal("no shipped topologies")
	}
	if got := topologyPattern(catalog, "not-a-topology"); got != "not-a-topology" {
		t.Fatalf("undeclared id = %q", got)
	}
}

func TestOptionsJudgeKeepsStageResultDespiteUnrelatedFinishedWorker(t *testing.T) {
	for _, restartBetweenPhases := range []bool{false, true} {
		name := "direct"
		if restartBetweenPhases {
			name = "after_restart"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			sqlDB := testdbfixture.Open(t, "options-stage-result.db")
			dir := t.TempDir()
			testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

			reg, err := workflowdef.RegistryFromDirs("")
			testutil.FailErr(t, "load shipped workflows", err)
			optionsManifest, err := reg.Get("options", "1.0.1")
			testutil.FailErr(t, "shipped options 1.0.1 manifest", err)

			makeMgr := func() (*workflow.RunManager, *runstate.Repository, *store.Repositories) {
				sessStore := store.NewSQL(sqlDB)
				wfStore := workflowpersistence.New(sqlDB)
				bpMgr := blueprint.NewManager(blueprint.NewFileStore(func(context.Context, string) (string, error) { return dir, nil }))
				mgr := workflow.NewManager(wfStore, sessStore, reg, nil)
				mgr.Blueprints.Getter = bpMgr
				mgr.Blueprints.Creator = blueprint.WorkflowBlueprintCreator{Manager: bpMgr}
				condReg, regErr := conditions.NewDefaultRegistry(conditionstest.Dependencies())
				testutil.FailErr(t, "conditions.NewDefaultRegistry", regErr)
				mgr.SetConditionRegistry(condReg)
				return mgr, wfStore, sessStore
			}

			mgr, wfStore, sessStore := makeMgr()
			sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)

			// Seed a user message and an unrelated finished worker summary in the transcript.
			testutil.FailErr(t, "append user message", sessStore.Transcript.AppendMessages(ctx, sess.ID, api.Message{
				ID: "msg-user-1", Role: api.MessageRoleUser, Content: "compare architecture options",
			}))
			testutil.FailErr(t, "append unrelated worker summary", sessStore.Transcript.AppendMessages(ctx, sess.ID, api.Message{
				ID:      "msg-unrelated-worker",
				Role:    api.MessageRoleSystem,
				Content: "UNRELATED_CHAT_WORKER_OUTPUT",
				WorkerSummary: &api.WorkerSummaryMeta{
					WorkerID:  "job-unrelated",
					AgentType: "repo-researcher",
					Status:    api.WorkerSummaryStatusComplete,
				},
			}))

			run, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
				WorkflowID: "options", WorkflowVersion: "1.0.1", Request: "compare options",
			})
			testutil.FailErr(t, "StartHuman options", err)

			// Create a real worker bound to the fan_out stage and record the stage result.
			records := workerrecords.New(sqlDB)
			actor := workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: sess.ID}
			w, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create-fanout-worker"}, workerrecords.WorkerSpec{
				Name: "option-scout", AgentType: "repo-researcher", ScopeMode: "read",
				WorkflowRunID: run.ID, WorkflowPhase: "fan_out", WorkflowWorkID: "fan_out-1",
			})
			testutil.FailErr(t, "CreateWorker", err)

			const wantStageOutput = "FAN_OUT_STAGE_ONLY_RESULT"
			testutil.FailErr(t, "RecordTopologyStages", mgr.Phases.RecordTopologyStages(
				ctx, run.ID,
				map[string]string{orchestration.TopologyBindStageFanOut: wantStageOutput},
				map[string][]string{orchestration.TopologyBindStageFanOut: {w.WorkerID}},
				"latency and maintainability",
			))

			if restartBetweenPhases {
				// Reopen workflow manager from SQLite before entering judge.
				mgr, wfStore, _ = makeMgr()
			}

			advanced, err := mgr.Phases.TryAutoAdvance(ctx, run.ID)
			testutil.FailErr(t, "TryAutoAdvance fan_out -> judge", err)
			if advanced.CurrentPhase != "judge" {
				t.Fatalf("phase = %q, want judge", advanced.CurrentPhase)
			}

			// StampEvidence runs when judge enters its review_loop; it must NOT overwrite
			// the fan_out stage result with the unrelated worker from the chat transcript.
			mgr.Verdicts.Evidence.EvidenceDigests = []review.EvidenceDigestSource{
				func(_ context.Context, runID string) string { return "facts of " + runID },
			}
			testutil.FailErr(t, "StampEvidence on judge", mgr.Verdicts.Evidence.StampEvidence(ctx, advanced, advanced.Revision))

			vars, err := wfStore.Runs.GetScaffoldVars(ctx, run.ID)
			testutil.FailErr(t, "GetScaffoldVars in judge", err)
			got := enteredTopologyOutput(optionsManifest, "judge", vars)
			if got != wantStageOutput {
				t.Fatalf("judge enteredTopologyOutput = %q, want %q", got, wantStageOutput)
			}
			if strings.Contains(got, "UNRELATED_CHAT_WORKER_OUTPUT") {
				t.Fatalf("judge topology output leaked unrelated worker: %q", got)
			}
			if digest, _ := vars["evidence_digest"].(string); digest != "facts of "+run.ID {
				t.Fatalf("judge evidence_digest = %q, want the facts of this run only", digest)
			}
		})
	}
}
