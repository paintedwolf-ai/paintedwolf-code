package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowcomposition "github.com/lycaon/lycaon/internal/workflow/composition"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowdrafts "github.com/lycaon/lycaon/internal/workflow/drafts"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	workflowruntime "github.com/lycaon/lycaon/internal/workflow/runtime"
	"github.com/lycaon/lycaon/internal/workflow/workflowtest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type countingSessionWorkflowStore struct {
	workflowdrafts.Store
	listCalls int
}

func (s *countingSessionWorkflowStore) ListBySession(ctx context.Context, sessionID string) ([]workflowdrafts.Record, error) {
	s.listCalls++
	return s.Store.ListBySession(ctx, sessionID)
}

func setupCoordinatorTurnFrameLoader(t *testing.T) (*workflowruntime.CoordinatorFrames, *wire.Session, *workflow.RunManager, workflowdrafts.Store) {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "ctx-loader.db")

	store := store.NewSQL(sqlDB)
	dir := t.TempDir()

	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	sess, err := store.Sessions.Create(context.Background(), wire.CreateSessionRequest{
		Posture: wire.SessionPostureSpec,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)

	sessionWF := workflowdrafts.NewSQL(sqlDB)
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)
	agents := orchestration.NewMemoryAgentRegistry()
	_ = orchestration.LoadRequiredAgentRegistry(context.Background(), agents)
	policy, err := workflowcomposition.LoadComposePolicy()
	testutil.FailErr(t, "workflowcomposition.LoadComposePolicy failed", err)
	composer := &workflowcomposition.Composer{
		SessionStore: sessionWF, Registry: reg, Agents: agents, Policy: policy,
	}
	manifest := `id: hotfix-session
version: 1.0.0
extends: plan@1.0.0
phases:
  - id: research
    activity_label: Test phase
    next: build
  - id: build
    activity_label: Test phase
    on_enter:
      set_posture: build
    complete_when: delegation_closeout_complete
`
	result, err := composer.Compose(context.Background(), workflowcomposition.ComposeRequest{
		SessionID: sess.ID, ManifestYAML: []byte(manifest), SessionPosture: sess.Posture,
		CreatedBy: workflowdrafts.Coordinator,
	})
	testutil.FailErr(t, "compose workflow manifest", err)
	manifestReg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "workflow.RegistryFromDirs failed", err)
	wfMgr := workflow.NewManager(workflowpersistence.New(sqlDB), store, manifestReg, nil)
	wfMgr.Resolver.SessionStore = sessionWF
	workflowtest.WireBlueprintDeps(wfMgr, dir)
	if _, err := wfMgr.Starts.StartHuman(context.Background(), sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "hotfix-session", WorkflowVersion: "1.0.0",
	}); err != nil {
		testutil.FailErr(t, "wfMgr.Starts.StartHuman failed", err)
	}
	_ = result
	loader := &workflowruntime.CoordinatorFrames{Runs: wfMgr.Store.Runs, Resolver: &wfMgr.Resolver, Snapshots: wfMgr.Snapshots, Policy: wfMgr.Policy, Obligations: wfMgr.Obligations, SessionStore: sessionWF}
	return loader, sess, wfMgr, sessionWF
}

type storedDefinition struct {
	runstate.RunsRepository
	text string
}

func (s storedDefinition) RunManifest(context.Context, string) (string, error) { return s.text, nil }

// A run whose workflow cannot be read any more is refused by name.
func TestCoordinatorTurnFrameNamesARunThatCannotContinue(t *testing.T) {
	loader, sess, manager, _ := setupCoordinatorTurnFrameLoader(t)
	run, err := manager.Store.Runs.ActiveBySession(t.Context(), sess.ID)
	testutil.FailErr(t, "read active run", err)
	other, err := workflowdef.EncodeRunManifest(workflowdef.Manifest{ID: "other", Version: "9.0.0"})
	testutil.FailErr(t, "encode another workflow", err)
	for name, resolver := range map[string]workflowcatalog.Resolver{
		"not in the catalog":       {Overlay: workflowdef.NewRegistry(nil)},
		"undecodable definition":   {Runs: storedDefinition{text: "{"}},
		"another run's definition": {Runs: storedDefinition{text: other}},
	} {
		t.Run(name, func(t *testing.T) {
			loader.Resolver = &resolver
			frame, err := loader.BuildCoordinatorTurnFrame(t.Context(), sess.ID, sess)
			if !runstate.RunCannotContinue(err) {
				t.Fatalf("frame error = %v, want a run that cannot continue", err)
			}
			got := frame.RunContext
			if got.RunID != run.ID || got.WorkflowID != run.WorkflowID || got.CurrentPhase != run.CurrentPhase || got.RunStatus != string(run.Status) {
				t.Fatalf("run context = %+v, want run %+v", got, run)
			}
		})
	}
}

type unreadObligations struct{}

func (unreadObligations) HostObligationHeldForRun(context.Context, *wire.WorkflowRun) (bool, error) {
	return false, runstate.Unread("host obligations of phase", errors.New("store cannot be read"))
}

// No turn goes by a frame that does not know whether the host holds the phase.
// The run was read, so the frame still names it.
func TestCoordinatorTurnFrameNeedsTheHostHold(t *testing.T) {
	loader, sess, manager, _ := setupCoordinatorTurnFrameLoader(t)
	run, err := manager.Store.Runs.ActiveBySession(t.Context(), sess.ID)
	testutil.FailErr(t, "read active run", err)
	loader.Obligations = unreadObligations{}
	frame, err := loader.BuildCoordinatorTurnFrame(t.Context(), sess.ID, sess)
	var hold *runstate.HostHoldUnreadError
	var unread *noticeerr.UnreadError
	if !errors.As(err, &hold) || !errors.As(err, &unread) || frame.RunContext.RunID != run.ID || frame.RunContext.CurrentPhase != run.CurrentPhase {
		t.Fatalf("frame = %+v, %v", frame.RunContext, err)
	}
}

func TestBuildCoordinatorTurnFrameActiveRunAndBrief(t *testing.T) {
	loader, sess, _, _ := setupCoordinatorTurnFrameLoader(t)
	frame, err := loader.BuildCoordinatorTurnFrame(context.Background(), sess.ID, sess)
	testutil.FailErr(t, "BuildCoordinatorTurnFrame", err)
	ctx := frame.RunContext
	if ctx.WorkflowID != "hotfix-session" {
		t.Fatalf("workflow_id = %q", ctx.WorkflowID)
	}
	if ctx.CurrentPhase != "research" {
		t.Fatalf("current_phase = %q", ctx.CurrentPhase)
	}
	if !ctx.HasComposeDraft {
		t.Fatal("expected compose draft")
	}
	if ctx.CoordinatorBrief == "" {
		t.Fatal("expected coordinator brief from compose summary")
	}
}

func TestBuildCoordinatorTurnFrameUsesOneWorkflowRevision(t *testing.T) {
	loader, sess, wfMgr, _ := setupCoordinatorTurnFrameLoader(t)
	active, err := wfMgr.Store.Runs.ActiveBySession(context.Background(), sess.ID)
	testutil.FailErr(t, "GetActive", err)
	frame, err := loader.BuildCoordinatorTurnFrame(context.Background(), sess.ID, sess)
	testutil.FailErr(t, "BuildCoordinatorTurnFrame", err)
	if frame.WorkflowRevision != active.Revision {
		t.Fatalf("frame revision = %d want %d", frame.WorkflowRevision, active.Revision)
	}
	if frame.RunContext.CurrentPhase != active.CurrentPhase {
		t.Fatalf("context phase = %q want %q", frame.RunContext.CurrentPhase, active.CurrentPhase)
	}
	currentRows := 0
	for _, phase := range frame.Runtime.Phases {
		if phase.ID == frame.RunContext.CurrentPhase {
			currentRows++
		}
	}
	if currentRows != 1 || frame.Runtime.PhaseExit == nil {
		t.Fatalf("runtime is not aligned to current phase: rows=%d exit=%#v", currentRows, frame.Runtime.PhaseExit)
	}
}

func TestBuildCoordinatorTurnFrameReadsComposeRecordsOnce(t *testing.T) {
	loader, sess, _, records := setupCoordinatorTurnFrameLoader(t)
	counting := &countingSessionWorkflowStore{Store: records}
	loader.SessionStore = counting
	_, err := loader.BuildCoordinatorTurnFrame(context.Background(), sess.ID, sess)
	testutil.FailErr(t, "BuildCoordinatorTurnFrame", err)
	if counting.listCalls != 1 {
		t.Fatalf("compose record reads = %d want 1", counting.listCalls)
	}
}

func TestBuildCoordinatorTurnFrameOmitsLastUserAskResponse(t *testing.T) {
	loader, sess, wfMgr, _ := setupCoordinatorTurnFrameLoader(t)
	run, err := wfMgr.Store.Runs.ActiveBySession(context.Background(), sess.ID)
	if err != nil || run == nil {
		t.Fatal("missing active run")
	}
	vars, err := wfMgr.Store.Runs.GetScaffoldVars(context.Background(), run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	if vars == nil {
		vars = map[string]any{}
	}
	vars["last_user_ask_response"] = map[string]any{
		"phase_id":      "ask-consume-1",
		"response":      "ship it",
		"response_type": "text",
		"resolved_by":   "user",
		"consumed":      false,
	}
	testutil.FailErr(t, "UpdateVars", wfMgr.Store.State.UpdateVars(context.Background(), run, "", vars))

	frame, err := loader.BuildCoordinatorTurnFrame(context.Background(), sess.ID, sess)
	testutil.FailErr(t, "BuildCoordinatorTurnFrame", err)
	enc, _ := json.Marshal(frame.RunContext)
	if strings.Contains(string(enc), "ship it") || strings.Contains(string(enc), "last_user_ask") {
		t.Fatalf("run context must not project last_user_ask_response: %s", enc)
	}
}

func TestBuildCoordinatorTurnFrameTracksLiveSatisfiedGate(t *testing.T) {
	loader, sess, wfMgr, _ := setupCoordinatorTurnFrameLoader(t)
	run, err := wfMgr.Store.Runs.ActiveBySession(context.Background(), sess.ID)
	testutil.FailErr(t, "GetActive", err)
	if run == nil {
		t.Fatal("missing active run")
	}
	vars, err := wfMgr.Store.Runs.GetScaffoldVars(context.Background(), run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	vars = runstate.SatisfyGateInVars(vars, "research_satisfied")
	testutil.FailErr(t, "UpdateVars", wfMgr.Store.State.UpdateVars(
		context.Background(), run, "", vars,
	))

	frame, err := loader.BuildCoordinatorTurnFrame(context.Background(), sess.ID, sess)
	testutil.FailErr(t, "BuildCoordinatorTurnFrame", err)
	if frame.Runtime.PhaseExit == nil || frame.Runtime.PhaseExit.Kind != "proof" {
		t.Fatalf("phase exit = %+v", frame.Runtime.PhaseExit)
	}
	if len(frame.RunContext.FailedLeaves) != 0 {
		t.Fatalf("satisfied live gate retained stale leaves: %v", frame.RunContext.FailedLeaves)
	}
	foundSatisfied := false
	for _, phase := range frame.Runtime.Phases {
		if phase.ID == frame.RunContext.CurrentPhase && len(phase.Gates) > 0 && phase.Gates[0].Satisfied {
			foundSatisfied = true
		}
	}
	if !foundSatisfied {
		t.Fatal("current phase gate is not satisfied")
	}
}

func TestEffectiveSummaryHelpers(t *testing.T) {
	now := time.Now().UTC()
	records := []workflowdrafts.Record{
		{
			WorkflowID: "a", Version: "1.0.0", CreatedAt: now.Add(-time.Hour),
			EffectiveSummary: wire.ComposeEffectiveSummary{CoordinatorBrief: "older"},
		},
		{
			WorkflowID: "b", Version: "1.0.0", CreatedAt: now,
			EffectiveSummary: wire.ComposeEffectiveSummary{
				CoordinatorBrief: "newest",
				Phases:           []wire.ComposePhaseSummary{{ID: "stub"}},
			},
		},
	}
	summary, ok := workflowdrafts.LatestEffectiveSummary(records)
	if !ok || summary.CoordinatorBrief != "newest" {
		t.Fatalf("latest = %+v ok=%v", summary, ok)
	}
	byKey, ok := workflowdrafts.EffectiveSummaryByKey(records, "a@1.0.0")
	if !ok || byKey.CoordinatorBrief != "older" {
		t.Fatalf("by key = %+v ok=%v", byKey, ok)
	}
}

func TestPlanResearchDepthNoneOmitsResearch(t *testing.T) {
	reg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	plan, err := reg.Get("plan", "1.0.0")
	testutil.FailErr(t, "reg.Get plan", err)
	vars := runstate.ApplyMergedParams(nil, map[string]string{
		"research_depth": "none",
		"auto_approve":   "true",
	})
	vars = runstate.StampDepthParamSkips(vars, plan)
	if !conditions.DotPathTruthy(vars, "phase_skipped.research") {
		t.Fatal("research_depth=none should omit research")
	}
	if conditions.DotPathTruthy(vars, "phase_skipped.review") {
		t.Fatal("research_depth=none alone must not skip transition-only review")
	}
}

type policyReadStore struct {
	runstate.RunsRepository
	run        *wire.WorkflowRun
	vars       map[string]any
	err        error
	reads      int
	splitReads int
}

func (s *policyReadStore) ActiveStateBySession(context.Context, string) (*wire.WorkflowRun, map[string]any, error) {
	s.reads++
	return s.run, s.vars, s.err
}
func (s *policyReadStore) ActiveBySession(context.Context, string) (*wire.WorkflowRun, error) {
	s.splitReads++
	return &wire.WorkflowRun{ID: "later-run", CurrentPhase: "later"}, nil
}
func (s *policyReadStore) GetScaffoldVars(context.Context, string) (map[string]any, error) {
	s.splitReads++
	return map[string]any{"revision": "later"}, nil
}

func TestPolicySourceUsesOneActiveRevision(t *testing.T) {
	_, sess, runs, _ := setupCoordinatorTurnFrameLoader(t)
	run, _, err := runs.Store.Runs.ActiveStateBySession(t.Context(), sess.ID)
	testutil.FailErr(t, "read initial workflow state", err)
	expected, err := runs.Policy.PolicySnapshot(t.Context(), sess.ID)
	testutil.FailErr(t, "capture expected workflow", err)
	store := &policyReadStore{RunsRepository: runs.Store.Runs, run: run, vars: map[string]any{"revision": "captured"}}
	runs.Policy.Runs = store
	state, err := runs.Policy.PolicySnapshot(t.Context(), sess.ID)
	testutil.FailErr(t, "capture policy state", err)
	if store.reads != 1 || store.splitReads != 0 {
		t.Fatalf("state reads=%d split reads=%d", store.reads, store.splitReads)
	}
	if state.RunID != run.ID || state.Phase != run.CurrentPhase || state.WorkflowID != run.WorkflowID || state.RunStatus != run.Status || state.Vars["revision"] != "captured" {
		t.Fatalf("mixed workflow revision: %+v", state)
	}
	if !reflect.DeepEqual(state.AllowedAgents, expected.AllowedAgents) || !reflect.DeepEqual(state.ManifestRules, expected.ManifestRules) || state.ReviewLoopActive != expected.ReviewLoopActive {
		t.Fatalf("policy projection changed revision: %+v", state)
	}
}

func TestPolicySourceDistinguishesAbsentRunAndReadFailure(t *testing.T) {
	store := &policyReadStore{}
	_, _, runs, _ := setupCoordinatorTurnFrameLoader(t)
	runs.Policy.Runs = store
	state, err := runs.Policy.PolicySnapshot(t.Context(), "session")
	testutil.FailErr(t, "capture absent workflow", err)
	if state.RunID != "" || len(state.AllowedAgents) == 0 || store.reads != 1 || store.splitReads != 0 {
		t.Fatalf("absent workflow facts=%+v reads=%d/%d", state, store.reads, store.splitReads)
	}
	store.err = errors.New("unavailable workflow store")
	_, err = runs.Policy.PolicySnapshot(t.Context(), "session")
	if !errors.Is(err, store.err) {
		t.Fatalf("store error became absent workflow: %v", err)
	}
}

type failedPolicyBlueprint struct{ err error }

func (g failedPolicyBlueprint) Get(context.Context, string, string) (*wire.Blueprint, error) {
	return nil, g.err
}

func TestPolicySourcePropagatesBlueprintFailure(t *testing.T) {
	_, sess, runs, _ := setupCoordinatorTurnFrameLoader(t)
	run, vars, err := runs.Store.Runs.ActiveStateBySession(t.Context(), sess.ID)
	testutil.FailErr(t, "read initial state", err)
	run.BlueprintPath = "plan.md"
	runs.Policy.Runs = &policyReadStore{RunsRepository: runs.Store.Runs, run: run, vars: vars}
	unavailable := errors.New("blueprint unavailable")
	runs.Blueprints.Getter = failedPolicyBlueprint{err: unavailable}
	_, err = runs.Policy.PolicySnapshot(t.Context(), sess.ID)
	if !errors.Is(err, unavailable) {
		t.Fatalf("blueprint read failure lost: %v", err)
	}
}

type missingBlueprintRules struct{ evaluated bool }

func (r *missingBlueprintRules) Evaluate(_ context.Context, eval rules.EvalContext) (*rules.RuleOutcome, error) {
	r.evaluated = eval.BlueprintPath == "plan.md" && eval.PlanContent == "" && eval.ToolArgs["path"] == "plan.md"
	return nil, nil
}
func TestPolicySourceMissingBlueprintRetainsRepairFacts(t *testing.T) {
	_, sess, runs, _ := setupCoordinatorTurnFrameLoader(t)
	run, vars, err := runs.Store.Runs.ActiveStateBySession(t.Context(), sess.ID)
	testutil.FailErr(t, "read initial state", err)
	run.BlueprintPath = "plan.md"
	runs.Policy.Runs = &policyReadStore{RunsRepository: runs.Store.Runs, run: run, vars: vars}
	runs.Blueprints.Getter = failedPolicyBlueprint{err: blueprint.ErrNotFound}
	source := runs.Policy.PolicySnapshot
	state, err := source(t.Context(), sess.ID)
	testutil.FailErr(t, "capture missing blueprint", err)
	if state.BlueprintPath != "plan.md" || state.PlanContent != "" {
		t.Fatalf("missing blueprint facts=%+v", state)
	}
	evaluator := &missingBlueprintRules{}
	engine := toolpolicy.NewEngine(toolpolicy.EngineDeps{Workflows: source, Rules: evaluator})
	err = engine.EvaluateInvoke(t.Context(), sess, "write", map[string]any{"path": "plan.md"})
	testutil.FailErr(t, "evaluate missing blueprint repair", err)
	if !evaluator.evaluated {
		t.Fatal("repair skipped ordinary policy evaluation")
	}
}

// A run saved while waiting carries no record of its approving phase; the
// pinned manifest's declaration on the current phase settles it, for archived
// versions as for current ones.
func TestPolicySnapshotReadsApprovalFromThePinnedPhase(t *testing.T) {
	_, sess, runs, _ := setupCoordinatorTurnFrameLoader(t)
	run, _, err := runs.Store.Runs.ActiveStateBySession(t.Context(), sess.ID)
	testutil.FailErr(t, "read workflow state", err)
	registry, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "load bundled workflows", err)
	declared := 0
	for key, manifest := range registry.All() {
		for _, id := range manifest.Phases {
			def, _ := manifest.PhaseByID(id)
			at := *run
			at.ID, at.WorkflowID, at.WorkflowVersion, at.CurrentPhase = "pinned-"+key, manifest.ID, manifest.Version, id
			runs.Policy.Runs = &policyReadStore{RunsRepository: runs.Store.Runs, run: &at, vars: map[string]any{"human_approval": map[string]any{"active": true}}}
			state, err := runs.Policy.PolicySnapshot(t.Context(), sess.ID)
			testutil.FailErr(t, "capture policy state for "+key, err)
			if state.PhaseHumanApproval != (def.HumanApproval != nil) {
				t.Fatalf("%s phase %q: PhaseHumanApproval = %v", key, id, state.PhaseHumanApproval)
			}
			if def.HumanApproval != nil {
				declared++
			}
		}
	}
	if declared == 0 {
		t.Fatal("no bundled workflow declares a human_approval phase")
	}
}

// Every catalogued version of a workflow, sealed ones included, reports the
// plan progress its workflow id declares, and an undeclared workflow none.
func TestPolicySnapshotPlanProgressFollowsTheWorkflowIDAcrossVersions(t *testing.T) {
	_, sess, runs, _ := setupCoordinatorTurnFrameLoader(t)
	run, _, err := runs.Store.Runs.ActiveStateBySession(t.Context(), sess.ID)
	testutil.FailErr(t, "read workflow state", err)
	registry, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "load bundled workflows", err)
	const plan = "---\nresearch_depth: none\n---\n## Goal\n\nx\n"
	progressByID := map[string]guidance.PlanProgress{}
	versions := map[string]int{}
	undeclared := 0
	for key, manifest := range registry.All() {
		at := *run
		at.ID, at.WorkflowID, at.WorkflowVersion, at.CurrentPhase = "pinned-"+key, manifest.ID, manifest.Version, manifest.Phases[0]
		runs.Policy.Runs = &policyReadStore{RunsRepository: runs.Store.Runs, run: &at, vars: map[string]any{}}
		state, err := runs.Policy.PolicySnapshot(t.Context(), sess.ID)
		testutil.FailErr(t, "capture policy state for "+key, err)
		wantMilestones, err := guidance.PlanMilestonesFor(manifest.ID)
		testutil.FailErr(t, "PlanMilestonesFor "+manifest.ID, err)
		if !reflect.DeepEqual(state.PlanMilestones, wantMilestones) {
			t.Fatalf("%s PlanMilestones = %+v, want catalog %+v", key, state.PlanMilestones, wantMilestones)
		}
		if len(state.PlanMilestones) == 0 {
			undeclared++
			continue
		}
		progress, err := guidance.ComputePlanProgress(t.Context(), state.PlanMilestones, plan, state.PlanMilestones.SkippedPhases(state.Vars), guidance.DispatchFromVars(state.Vars))
		testutil.FailErr(t, "compute plan progress for "+key, err)
		if want, seen := progressByID[manifest.ID]; seen && !reflect.DeepEqual(progress, want) {
			t.Fatalf("%s progress differs from another version: %+v vs %+v", key, progress, want)
		}
		progressByID[manifest.ID] = progress
		versions[manifest.ID]++
	}
	multiVersion := false
	for id, n := range versions {
		if progressByID[id].ProgressChecklist == "" {
			t.Fatalf("%s declares milestones but reports no checklist", id)
		}
		multiVersion = multiVersion || n > 1
	}
	if !multiVersion || undeclared == 0 {
		t.Fatalf("population lacks a multi-version declared workflow (%v) or an undeclared one (%d)", versions, undeclared)
	}
}

type recordingObligationHolds struct {
	seen *wire.WorkflowRun
	held bool
}

func (r *recordingObligationHolds) HostObligationHeldForRun(_ context.Context, run *wire.WorkflowRun) (bool, error) {
	r.seen = run
	return r.held, nil
}

func TestCoordinatorTurnFrameChecksObligationsForTheReadRun(t *testing.T) {
	loader, sess, manager, _ := setupCoordinatorTurnFrameLoader(t)
	active, err := manager.Store.Runs.ActiveBySession(t.Context(), sess.ID)
	testutil.FailErr(t, "read active run", err)

	holds := &recordingObligationHolds{held: true}
	loader.Obligations = holds

	frame, err := loader.BuildCoordinatorTurnFrame(t.Context(), sess.ID, sess)
	testutil.FailErr(t, "BuildCoordinatorTurnFrame", err)
	if holds.seen == nil || holds.seen.ID != active.ID {
		t.Fatalf("HostObligationHeldForRun saw run %+v, want %q", holds.seen, active.ID)
	}
	if !frame.RunContext.PhaseHostHeld {
		t.Fatal("PhaseHostHeld = false, want true")
	}
}
