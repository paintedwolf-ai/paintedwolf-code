//go:build integration

package session_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	repotest "github.com/lycaon/lycaon/internal/testsetup/repoinfo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubWorkerContext struct {
	ctx inject.WorkerLegContext
}

func (s *stubWorkerContext) BuildWorkerPromptContext(_ context.Context, _ string, _ *api.Session) (inject.WorkerLegContext, error) {
	return s.ctx, nil
}

func setupWorkerPromptFixture(t *testing.T) (*session.Host, *store.Repositories, *llmtest.RecordingClient) {
	t.Helper()
	t.Setenv("LYCAON_LLM_MOCK", "1")
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern: ".",
		Text:    "ok",
	}}}))
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	agents := orchestration.NewMemoryAgentRegistry()
	if err := orchestration.LoadRequiredAgentRegistry(context.Background(), agents); err != nil {
		testutil.FailErr(t, "LoadRequiredAgentRegistry", err)
	}
	mgr.Profiles.SetAgentRegistry(agents)
	wirePromptTestManager(t, mgr)
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	mgr.Coordinator.ConfigureBoard(&board.InjectBuilder{SnapshotBuilder: &board.SnapshotBuilder{
		Repo: repotest.NewProvider(t),
		Git:  git.NewManager(),
	}}, board.DefaultInjectFormatter(), mgr.Promotion)
	return mgr, store, rec
}

func wireSkillsCatalogForPromptTest(t *testing.T, mgr *session.Host) {
	t.Helper()
	surfaces, err := settings.NewTrustSurfacesStoreAt(filepath.Join(t.TempDir(), "trust-surfaces.yaml"))
	testutil.FailErr(t, "trust surfaces", err)
	mgr.SetEffectiveCatalogDeps(configlayout.FindModuleRoot(), extpacks.Active(), surfaces)
}

func TestChildPromptIncludesWorkerContextBlock(t *testing.T) {
	mgr, store, rec := setupWorkerPromptFixture(t)
	mgr.SetWorkerContextBuilder(&stubWorkerContext{ctx: inject.WorkerLegContext{
		LegID:              "leg-implement-1",
		WorkflowID:         "default-pipeline",
		PhaseID:            "implement",
		TopologyPattern:    "pipeline",
		CompletionCriteria: []string{"job:complete"},
		LegTools:           []string{"read", "write"},
		Checklist:          []string{implementVerifyChecklist},
	}})

	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module worker.board\n"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "mgr.Create failed", err)
	testdbseed.BindSessionWorkspace(t, store.DB(), parent.ID, dir)
	child, err := mgr.Workers.SpawnChild(ctx, parent.ID, api.SpawnChildRequest{
		AgentType: orchestration.ProfileImplementer,
		Prompt:    "implement feature",
	})
	testutil.FailErr(t, "mgr.Workers.SpawnChild failed", err)
	if _, err := mgr.Submissions.Prompt(ctx, child.ID, "implement feature"); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}
	var legBlock string
	for _, msg := range rec.LastRequest().Messages {
		if msg.Role != api.MessageRoleSystem {
			continue
		}
		if strings.Contains(msg.Content, inject.WorkerLegInjectSentinel) {
			legBlock = msg.Content
		}
	}
	if legBlock == "" {
		t.Fatalf("messages = %+v", rec.LastRequest().Messages)
	}
	if !strings.Contains(legBlock, "leg-implement-1") {
		t.Fatalf("leg block = %q", legBlock)
	}
	if !strings.Contains(legBlock, "lycaon-worker-leg:v1") {
		t.Fatalf("leg block missing inject sentinel: %q", legBlock)
	}
	if !strings.Contains(legBlock, "phase_id: implement") || !strings.Contains(legBlock, "- read") {
		t.Fatalf("leg block missing phase or tools: %q", legBlock)
	}
}

func TestChildPromptIncludesPlaybookWhenMatched(t *testing.T) {
	mgr, store, rec := setupWorkerPromptFixture(t)
	mgr.SetWorkerContextBuilder(&stubWorkerContext{ctx: inject.WorkerLegContext{
		Checklist: []string{implementVerifyChecklist, "Branch on Code: from tool rejects"},
	}})

	ctx := context.Background()
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "mgr.Create failed", err)
	child, err := mgr.Workers.SpawnChild(ctx, parent.ID, api.SpawnChildRequest{
		AgentType: orchestration.ProfileImplementer,
		Prompt:    "go",
	})
	testutil.FailErr(t, "mgr.Workers.SpawnChild failed", err)
	if _, err := mgr.Submissions.Prompt(ctx, child.ID, "go"); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}
	found := false
	for _, msg := range rec.LastRequest().Messages {
		if msg.Role == api.MessageRoleSystem && strings.Contains(msg.Content, implementVerifyChecklist) {
			found = true
		}
	}
	if !found {
		t.Fatal("playbook line missing from worker context")
	}
}

func TestChildPromptDistinctAgentTypes(t *testing.T) {
	mgr, store, rec := setupWorkerPromptFixture(t)
	mgr.SetWorkerContextBuilder(&stubWorkerContext{ctx: inject.WorkerLegContext{Checklist: []string{"x"}}})

	ctx := context.Background()
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "mgr.Create failed", err)
	implChild, err := mgr.Workers.SpawnChild(ctx, parent.ID, api.SpawnChildRequest{
		AgentType: orchestration.ProfileImplementer,
		Prompt:    "implement",
	})
	testutil.FailErr(t, "mgr.Workers.SpawnChild failed", err)
	if _, err := mgr.Submissions.Prompt(ctx, implChild.ID, "implement"); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}
	var implL1 string
	for _, msg := range rec.LastRequest().Messages {
		if msg.Role == api.MessageRoleSystem && !strings.Contains(msg.Content, inject.WorkerLegInjectSentinel) {
			implL1 = msg.Content
			break
		}
	}

	reviewerChild, err := mgr.Workers.SpawnChild(ctx, parent.ID, api.SpawnChildRequest{
		AgentType: "plan-reviewer",
		Prompt:    "review plan",
	})
	testutil.FailErr(t, "mgr.Workers.SpawnChild failed", err)
	if _, err := mgr.Submissions.Prompt(ctx, reviewerChild.ID, "review plan"); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}
	var reviewL1 string
	for _, msg := range rec.LastRequest().Messages {
		if msg.Role == api.MessageRoleSystem && !strings.Contains(msg.Content, inject.WorkerLegInjectSentinel) {
			reviewL1 = msg.Content
			break
		}
	}
	if implL1 == "" || reviewL1 == "" {
		t.Fatal("expected L1 system prompts for both workers")
	}
	if implL1 == reviewL1 {
		t.Fatal("implementer and plan-reviewer L1 personas must differ")
	}
	if !strings.Contains(reviewL1, "advisory") {
		t.Fatalf("plan-reviewer L1 = %q", reviewL1)
	}
}

func TestCoordinatorPromptUnchanged(t *testing.T) {
	mgr, store, rec := setupWorkerPromptFixture(t)
	mgr.SetWorkerContextBuilder(&stubWorkerContext{ctx: inject.WorkerLegContext{
		LegID: "should-not-appear",
	}})

	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "mgr.Create failed", err)
	if _, err := mgr.Submissions.Prompt(ctx, sess.ID, "coordinate"); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}
	for _, msg := range rec.LastRequest().Messages {
		exposure.Absent(t, msg.Content, inject.WorkerLegInjectSentinel)
	}
}

func TestWorkerPromptExposesApplicableSkillsWithoutBialy(t *testing.T) {
	mgr, store, _ := setupWorkerPromptFixture(t)
	ledger := turnload.NewLedger()
	mgr.Coordinator.Loading.SetLedger(ledger)
	wireSkillsCatalogForPromptTest(t, mgr)
	mgr.SetWorkerContextBuilder(&stubWorkerContext{ctx: inject.WorkerLegContext{Checklist: []string{"survey"}}})

	ctx := context.Background()
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "mgr.Create", err)
	child, err := mgr.Workers.SpawnChild(ctx, parent.ID, api.SpawnChildRequest{
		AgentType: orchestration.ProfileRepoResearcher,
		Prompt:    "trace the relevant code",
	})
	testutil.FailErr(t, "mgr.Workers.SpawnChild", err)
	curated := map[string]bool{}
	for _, sk := range mgr.Profiles.CompileMachine(ctx, child, orchestration.ProfileRepoResearcher).Surface.Skills {
		curated[sk.Name] = true
	}
	for _, name := range []string{"investigate-code-history", "trace-a-system-invariant"} {
		if !curated[name] {
			t.Fatalf("repo researcher missing curated skill %q", name)
		}
	}
	for _, name := range []string{"verify-a-change", "commit-in-logical-groups"} {
		if curated[name] {
			t.Fatalf("repo researcher received skill outside its agent definition: %q", name)
		}
	}
	if _, err := mgr.Submissions.Prompt(ctx, child.ID, "trace the relevant code"); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt", err)
	}

	if !ledger.FullCatalog(child.ID) {
		t.Fatal("absent selector did not activate full permitted catalog")
	}
}

func TestCoordinatorInvestigateIndexesAllSkills(t *testing.T) {
	mgr, store, _ := setupWorkerPromptFixture(t)
	wireSkillsCatalogForPromptTest(t, mgr)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "mgr.Create", err)
	listed := map[string]bool{}
	for _, sk := range mgr.Profiles.CompileMachine(ctx, sess, prompts.CoordinatorProfileID).Surface.Skills {
		listed[sk.Name] = true
	}
	for _, name := range []string{
		"commit-in-logical-groups",
		"diagnose-a-tls-failure",
		"orchestrate-a-large-task",
		"reach-a-network-service",
		"trace-a-system-invariant",
		"use-secrets-without-reading-them",
	} {
		if !listed[name] {
			t.Fatalf("coordinator roster missing %q", name)
		}
	}
	// No host-resource service is wired, so a skill gated on docker or podman stays unadvertised.
	if listed["run-the-project-stack"] {
		t.Fatal("coordinator roster advertised a skill whose host resources are unmet")
	}
}

// Pending human approval suppresses the coordinator wake.
func TestLoopSkippedInApprovePhase(t *testing.T) {
	fix := setupLoopFixture(t, settings.DefaultSessionLimits())
	ctx := context.Background()
	run, err := fix.wfMgr.Store.Runs.ActiveBySession(ctx, fix.sess.ID)
	if err != nil || run == nil {
		t.Fatal("missing run")
	}
	run.CurrentPhase = "approve"
	if err := runstatetest.Save(ctx, fix.wfMgr.Store, run); err != nil {
		testutil.FailErr(t, "fix.wfMgr.Store.Update failed", err)
	}
	vars, err := fix.wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	vars = runstate.StampHumanApprovalPhase(vars, &workflowdef.HumanApprovalConfig{}, run.BlueprintPath)
	vars = runstate.SetHumanApprovalReady(vars, true)
	testutil.FailErr(t, "UpdateVars", fix.wfMgr.Store.State.UpdateVars(ctx, run, t.TempDir(), vars))
	before, _ := fix.store.Transcript.GetMessages(ctx, fix.sess.ID)
	fix.mgr.Coordinator.Runtime.CoordinatorLoop().Nudges.Nudge(ctx, fix.sess.ID, anchor.LegFinished, anchor.LegFinished, "leg-1", anchor.Envelope{})
	fix.mgr.Coordinator.WaitForTurns(t.Context())
	after, err := fix.store.Transcript.GetMessages(ctx, fix.sess.ID)
	testutil.FailErr(t, "fix.store.GetMessages failed", err)
	if len(after) != len(before) {
		t.Fatalf("expected no auto-prompt in approve; before=%d after=%d", len(before), len(after))
	}
}

func TestLoopNoKickPlusSentinel(t *testing.T) {
	fix := setupLoopFixture(t, settings.DefaultSessionLimits())
	ctx := context.Background()
	fix.mgr.Coordinator.Runtime.CoordinatorLoop().Nudges.Nudge(ctx, fix.sess.ID, anchor.LegFinished, anchor.LegFinished, "leg-1", anchor.Envelope{})
	fix.mgr.Coordinator.WaitForTurns(t.Context())
	msgs, err := fix.store.Transcript.GetMessages(ctx, fix.sess.ID)
	testutil.FailErr(t, "fix.store.GetMessages failed", err)
	for _, msg := range msgs {
		if msg.Role != api.MessageRoleUser {
			continue
		}
	}
}
