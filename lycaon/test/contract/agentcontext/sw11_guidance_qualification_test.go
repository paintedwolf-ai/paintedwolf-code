package contract

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/testutil"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestSW11GuidanceInventoryAndSurfaceOfferParity(t *testing.T) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	contractcheck.ActivateStockCatalog(t)
	engine := contractcheck.BundledPromptEngineForRoot(t)
	renderer := prompts.NewInjectRenderer(engine)
	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "load tool profiles", err)

	// 1. Coordinator surface placement matrix (with and without folders).
	planWithFolder, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: "implement_investigate"}, 1)
	contractcheck.FailErr(t, "compile implement_investigate with folder", err)
	if !slices.Contains(planWithFolder.ImmediateNames(), "command") {
		t.Fatalf("implement_investigate must offer command, got immediate=%v", planWithFolder.ImmediateNames())
	}
	planNoFolder, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: "implement_investigate"}, 0)
	contractcheck.FailErr(t, "compile implement_investigate no folder", err)
	if slices.Contains(planNoFolder.ImmediateNames(), "command") || slices.Contains(planNoFolder.DeferredNames(), "command") {
		t.Fatalf("0-folder surface must omit command: immediate=%v deferred=%v", planNoFolder.ImmediateNames(), planNoFolder.DeferredNames())
	}

	// 2. Render command-jobs, process-finished, process-refused, and bundled skills for each kind of reader.
	roots := []projectroot.RootRef{{ID: "r1", Label: "repo", Path: "/workspace/repo", IsPrimary: true}}
	for _, tc := range []struct {
		name      string
		profileID string
		surfaceID string
	}{
		{name: "coordinator_investigate", profileID: prompts.CoordinatorProfileID, surfaceID: "implement_investigate"},
		{name: "coordinator_orchestrate", profileID: prompts.CoordinatorProfileID, surfaceID: "implement_routing"},
		{name: "worker_implement", profileID: "implement"},
		{name: "worker_web_research_restricted", profileID: "web_research"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, rErr := prompts.NewReader(prompts.HostFacts{
				Profiles:    sandbox.ProfilesFor(profiles, len(roots) > 0),
				RootCount:   len(roots),
				HasGit:      true,
				WebSearch:   true,
				SessionMode: "agent",
			}, prompts.TurnProjection{ProfileID: tc.profileID, SurfaceID: tc.surfaceID, Declared: true})
			contractcheck.FailErr(t, "new reader", rErr)
			baseVars := prompts.AgentPromptSurfaceTemplateVars(prompts.AgentPromptSurface{
				SessionScratchDir: "/scratch/sess-1",
				Posture:           gate.PostureBalanced,
			})
			prompts.MergeWorkspaceRootsVars(baseVars, roots, "r1")
			vars, vErr := prompts.Vars(reader, baseVars)
			contractcheck.FailErr(t, "merge vars", vErr)
			now := time.Now().UTC()
			jobs := []bgprocess.JobSnapshot{{
				Handle: "cmd-1", Mode: bgprocess.JobModeBackground, OriginTool: "command",
				StartedAt: now.Add(-3 * time.Second),
			}}
			jobsRendered := inject.RenderCommandJobsBlock(t.Context(), renderer, reader, "sess-1", jobs, now, tc.surfaceID)
			if !strings.Contains(jobsRendered, "handle=cmd-1") {
				t.Fatalf("missing job ledger row:\n%s", jobsRendered)
			}

			vars["command_completion"], vars["commands_finished"] = "handle=cmd-1 exit_code=0", true
			finRendered, fErr := engine.Render(context.Background(), "guidance/coordinator-process-finished.md", vars)
			contractcheck.FailErr(t, "render coordinator-process-finished", fErr)
			if !strings.Contains(finRendered, "stopped_by_user") {
				t.Fatalf("expected stopped_by_user non-relaunch guidance:\n%s", finRendered)
			}

			vars["command_refusal"] = "handle=cmd-1 refused network"
			refRendered, rfErr := engine.Render(context.Background(), "guidance/coordinator-process-refused.md", vars)
			contractcheck.FailErr(t, "render coordinator-process-refused", rfErr)
			if !strings.Contains(refRendered, "handle=cmd-1 refused network") {
				t.Fatalf("expected live refusal guidance:\n%s", refRendered)
			}
		})
	}

	// Verify shipped watch-touching skills and Android reference render cleanly within budgets.
	loadedSkills, diags := extpacks.LoadEffectiveSkills(extpacks.Active())
	if len(diags) > 0 {
		t.Fatalf("unexpected skill diagnostics: %+v", diags)
	}
	bySkill := map[string]skills.Skill{}
	for _, sk := range loadedSkills {
		bySkill[sk.Name] = sk
	}
	for _, name := range []string{"run-a-throwaway-service", "test-stripe-webhooks", "verify-a-change", "run-the-project-stack", "build-and-test-mobile-apps"} {
		sk, ok := bySkill[name]
		if !ok {
			t.Fatalf("missing bundled skill %q", name)
		}
		if len(sk.Body) == 0 || len(sk.Body) > skills.BundledBodyBudget {
			t.Fatalf("skill %q body bytes = %d outside 1..%d", name, len(sk.Body), skills.BundledBodyBudget)
		}
	}
	androidRef, err := bySkill["build-and-test-mobile-apps"].ReadResource("references/build_and_test_android.md")
	contractcheck.FailErr(t, "read android reference", err)
	if !strings.Contains(string(androidRef), "sys.boot_completed") {
		t.Fatalf("android reference must retain sys.boot_completed readiness requirement")
	}

	// 3. OAR policy rules and host-turn closeout invariants.
	// Verify all WATCH_* OAR policy rules load, every declared fact/function has a
	// validated typed host binding, and conformance passes.
	contractcheck.FailErr(t, "install bundled anchors", anchorcatalog.InstallBundled())
	bindings, err := oar.HostBindings(oar.InstalledEngineDeclaration())
	contractcheck.FailErr(t, "assemble OAR host bindings", err)
	if len(bindings.Environment().Facts) == 0 {
		t.Fatal("installed OAR host bindings resolved zero declared facts")
	}
	loader, err := oar.NewLoader("")
	contractcheck.FailErr(t, "new OAR loader", err)
	policySet, err := loader.LoadEffectivePolicy()
	contractcheck.FailErr(t, "load effective OAR policy", err)
	for _, code := range []string{
		"WATCH_CAPACITY_REACHED",
		"WATCH_CONDITION_INVALID",
		"WATCH_DRAFT_DISMISSED",
		"WATCH_DRAFT_INVALID",
		"WATCH_EXPIRY_INVALID",
		"WATCH_HANDLE_UNKNOWN",
		"WATCH_REPEAT_UNSUPPORTED",
		"WATCH_WAKE_NOT_ALLOWED",
		"COORDINATOR_HOST_TURN_REQUIRES_WAIT",
	} {
		rule, ok := policySet.Get(code)
		if !ok {
			t.Fatalf("missing OAR policy rule %q", code)
		}
		if rule.Effect != oarcore.EffectBlock {
			t.Fatalf("rule %q effect = %q, want block", code, rule.Effect)
		}
	}

	// Quiet watch collection on an ordinary synthesis-capable turn does NOT trigger COORDINATOR_HOST_TURN_REQUIRES_WAIT.
	closeoutRule, _ := policySet.Get("COORDINATOR_HOST_TURN_REQUIRES_WAIT")
	gc := oar.NewGuardContext()
	gc.Workflow.BatchClosed = false
	gc.Session.IsHostCycleTurn = false
	gc.Session.LastAssistant = "Checked the build and summarized the result."
	gc.Session.SurfaceMayFinish = true
	gc.Workers.WorkersIdle = true
	fired, err := oar.EvaluateCondition(closeoutRule.When, gc)
	contractcheck.FailErr(t, "evaluate closeout with quiet collection", err)
	if fired {
		t.Fatalf("quiet collection unexpectedly fired COORDINATOR_HOST_TURN_REQUIRES_WAIT")
	}

	// Host cycle turn with open progress steps and no tool call DOES trigger COORDINATOR_HOST_TURN_REQUIRES_WAIT.
	gc.Session.IsHostCycleTurn = true
	gc.Progress.ProgressHasOpenSteps = true
	firedOpen, err := oar.EvaluateCondition(closeoutRule.When, gc)
	contractcheck.FailErr(t, "evaluate host cycle closeout with open steps", err)
	if !firedOpen {
		t.Fatalf("expected COORDINATOR_HOST_TURN_REQUIRES_WAIT when host cycle has open steps")
	}

	// Run full shared OAR conformance corpus.
	corpusDir := oar.FindCorpusDir(testutil.CheckoutRoot(t))
	outcomes, err := oar.RunCorpusDir(context.Background(), corpusDir)
	contractcheck.FailErr(t, "run OAR corpus", err)
	for _, out := range outcomes {
		if out.Status != "pass" && out.Status != "skip" {
			t.Fatalf("OAR corpus fixture %s failed: %s", out.ID, out.Reason)
		}
	}
}
