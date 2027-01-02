package contract

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/ingestion"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// TestManagedSecretAndPythonHostProductionAuthorities closes GAP-01, GAP-03,
// GAP-07, GAP-09, GAP-10, and GAP-13 by driving real FreezeTurnAuthority and
// FreezeWorkerAuthority renders (never synthetic maps) across PythonHost classes,
// Ask vs Agent modes, and on-branch vs off-branch / read-only workers.
func TestManagedSecretAndPythonHostProductionAuthorities(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	domains, err := hoststate.DefaultSeedDomains()
	contractcheck.FailErr(t, "seed domains", err)
	engine := bundledPromptEngine()

	// 1. Coordinator matrix: all 5 PythonHost classes x {Agent/Build, Ask/Build, Agent/Spec}.
	type coordCase struct {
		name              string
		mode              api.SessionMode
		posture           api.SessionPosture
		py                hoststate.PythonHostClass
		wantPySecrets     bool
		wantProcessEnvAdm bool
	}
	coordCases := []coordCase{
		{"agent_build_full", api.SessionModeAgent, api.SessionPostureBuild, hoststate.PythonHostInstalledProject, true, true},
		{"agent_build_no_resolver", api.SessionModeAgent, api.SessionPostureBuild, hoststate.PythonHostNoResolver, false, true},
		{"agent_build_no_runtime", api.SessionModeAgent, api.SessionPostureBuild, hoststate.PythonHostNoRuntime, false, true},
		{"agent_build_unavailable", api.SessionModeAgent, api.SessionPostureBuild, hoststate.PythonHostUnavailable, false, true},
		{"agent_build_no_project", api.SessionModeAgent, api.SessionPostureBuild, hoststate.PythonHostNoProject, false, true},
		{"ask_build_full", api.SessionModeAsk, api.SessionPostureBuild, hoststate.PythonHostInstalledProject, false, false},
		{"agent_spec_full", api.SessionModeAgent, api.SessionPostureSpec, hoststate.PythonHostInstalledProject, false, false},
	}

	var posCoordAuth, negCoordAuth hoststate.TurnAuthority
	for _, tc := range coordCases {
		st, err := hoststate.ResolveCoordinatorSeed(domains, hoststate.CoordinatorSeed{
			OverlayIndex:    0,
			SessionMode:     tc.mode,
			Posture:         tc.posture,
			WorkflowState:   hoststate.WorkflowAmbientIdle,
			RootTopology:    hoststate.RootsSingleGit,
			Loading:         hoststate.LoadingFloorOnly,
			WebSearch:       true,
			ApprovalPosture: gate.PostureBalanced,
			TempState:       hoststate.TempScratchOnly,
			MCPState:        hoststate.MCPNone,
			PythonHostClass: tc.py,
		})
		contractcheck.FailErr(t, "resolve coordinator "+tc.name, err)
		if st.Excluded {
			t.Fatalf("coordinator case %s unexpectedly excluded: %s", tc.name, st.ExcludedReason)
		}
		auth, err := hoststate.FreezeTurnAuthority(ctx, st)
		contractcheck.FailErr(t, "freeze coordinator "+tc.name, err)
		facts := auth.Reader.Facts()
		gotPy, _ := facts["python_resolves_secrets"].(bool)
		gotEnv, _ := facts["secret_process_env_admitted"].(bool)
		if gotPy != tc.wantPySecrets {
			t.Errorf("coordinator %s: python_resolves_secrets = %t, want %t", tc.name, gotPy, tc.wantPySecrets)
		}
		if gotEnv != tc.wantProcessEnvAdm {
			t.Errorf("coordinator %s: secret_process_env_admitted = %t, want %t", tc.name, gotEnv, tc.wantProcessEnvAdm)
		}
		if err := assertManagedSecretUnitRender(ctx, engine, "coordinator/"+tc.name, facts); err != nil {
			t.Error(err)
		}
		if tc.name == "agent_build_full" {
			posCoordAuth = auth
		}
		if tc.name == "ask_build_full" {
			negCoordAuth = auth
		}
	}

	// 2. Worker matrix: on-branch vs main-branch vs read-only Ask x PythonHost classes.
	type workerCase struct {
		name              string
		agentID           string
		parentMode        api.SessionMode
		posture           api.SessionPosture
		branch            hoststate.WorkerBranchView
		py                hoststate.PythonHostClass
		wantPySecrets     bool
		wantProcessEnvAdm bool
		loading           hoststate.WorkerLoadingMode
	}
	workerCases := []workerCase{
		{"impl_on_branch_full", "implementer", api.SessionModeAgent, api.SessionPostureBuild, hoststate.BranchIsolatedWorker, hoststate.PythonHostInstalledProject, true, true, hoststate.WorkerLoadingAllLoaded},
		{"impl_on_branch_no_resolver", "implementer", api.SessionModeAgent, api.SessionPostureBuild, hoststate.BranchIsolatedWorker, hoststate.PythonHostNoResolver, false, true, hoststate.WorkerLoadingAllLoaded},
		{"impl_on_branch_no_runtime", "implementer", api.SessionModeAgent, api.SessionPostureBuild, hoststate.BranchIsolatedWorker, hoststate.PythonHostNoRuntime, false, true, hoststate.WorkerLoadingAllLoaded},
		{"impl_on_branch_unavailable", "implementer", api.SessionModeAgent, api.SessionPostureBuild, hoststate.BranchIsolatedWorker, hoststate.PythonHostUnavailable, false, true, hoststate.WorkerLoadingAllLoaded},
		{"impl_on_branch_no_project", "implementer", api.SessionModeAgent, api.SessionPostureBuild, hoststate.BranchIsolatedWorker, hoststate.PythonHostNoProject, false, true, hoststate.WorkerLoadingAllLoaded},
		{"impl_main_branch_full", "implementer", api.SessionModeAgent, api.SessionPostureBuild, hoststate.BranchMainGit, hoststate.PythonHostInstalledProject, false, true, hoststate.WorkerLoadingAllLoaded},
		{"researcher_ask_full", "repo-researcher", api.SessionModeAsk, api.SessionPostureSpec, hoststate.BranchMainGit, hoststate.PythonHostInstalledProject, false, false, hoststate.WorkerLoadingStickyOnly},
	}

	var posWorkerAuth, negWorkerAuth hoststate.TurnAuthority
	for _, tc := range workerCases {
		ws, err := hoststate.ResolveWorkerSeed(ctx, domains, hoststate.WorkerSeed{
			OverlayIndex:      0,
			AgentID:           tc.agentID,
			Posture:           tc.posture,
			BranchView:        tc.branch,
			RootCount:         1,
			Loading:           tc.loading,
			ParentSessionMode: tc.parentMode,
			WebSearch:         true,
			ApprovalPosture:   gate.PostureBalanced,
			TempState:         hoststate.TempNone,
			MCPState:          hoststate.MCPNone,
			PythonHostClass:   tc.py,
		})
		contractcheck.FailErr(t, "resolve worker "+tc.name, err)
		if ws.Excluded {
			t.Fatalf("worker case %s unexpectedly excluded: %s", tc.name, ws.ExcludedReason)
		}
		auth, err := hoststate.FreezeWorkerAuthority(ctx, ws)
		contractcheck.FailErr(t, "freeze worker "+tc.name, err)
		facts := auth.Reader.Facts()
		gotPy, _ := facts["python_resolves_secrets"].(bool)
		gotEnv, _ := facts["secret_process_env_admitted"].(bool)
		if gotPy != tc.wantPySecrets {
			t.Errorf("worker %s: python_resolves_secrets = %t, want %t", tc.name, gotPy, tc.wantPySecrets)
		}
		if gotEnv != tc.wantProcessEnvAdm {
			t.Errorf("worker %s: secret_process_env_admitted = %t, want %t", tc.name, gotEnv, tc.wantProcessEnvAdm)
		}
		if err := assertManagedSecretUnitRender(ctx, engine, "worker/"+tc.name, facts); err != nil {
			t.Error(err)
		}
		if tc.name == "impl_on_branch_full" {
			posWorkerAuth = auth
		}
		if tc.name == "researcher_ask_full" {
			negWorkerAuth = auth
		}
	}

	// 3. GAP-09 + GAP-10: Render all 6 managed-secret skills + their resources
	// through real production FreezeTurnAuthority / FreezeWorkerAuthority readers
	// for paired positive and negative witnesses.
	secretSkills := []string{
		"use-secrets-without-reading-them",
		"emulate-aws-locally",
		"deploy-to-a-hosting-platform",
		"inspect-a-database",
		"verify-a-backup-and-restore",
		"plan-a-database-migration",
	}
	corpus := stockSkillCorpus(t)
	byName := make(map[string]int, len(corpus))
	for i, sk := range corpus {
		byName[sk.Name] = i
	}
	authorities := []struct {
		label string
		auth  hoststate.TurnAuthority
	}{
		{"coord_pos", posCoordAuth},
		{"coord_neg", negCoordAuth},
		{"worker_pos", posWorkerAuth},
		{"worker_neg", negWorkerAuth},
	}
	for _, skillName := range secretSkills {
		idx, ok := byName[skillName]
		if !ok {
			t.Fatalf("stock managed-secret skill %q missing from corpus", skillName)
		}
		sk := corpus[idx]
		for _, a := range authorities {
			facts := a.auth.Reader.Facts()
			resolves, _ := facts["python_resolves_secrets"].(bool)
			var rendered strings.Builder
			for _, part := range renderSkillParts(t, sk, facts) {
				rendered.WriteString(part.Text)
				rendered.WriteByte('\n')
			}
			text := rendered.String()
			if strings.Contains(text, "command.env") || strings.Contains(text, "verify.env") {
				t.Errorf("%s (%s): rendered forbidden command.env/verify.env", skillName, a.label)
			}
			if skillName == managedSecretSkill {
				hasPyNote := strings.Contains(text, "Never print the variable to check it.")
				if hasPyNote != resolves {
					t.Errorf("%s (%s): Python verification guidance present=%t, want python_resolves_secrets=%t",
						skillName, a.label, hasPyNote, resolves)
				}
			}
		}
	}

	// 4. Negative control: breaking a witnessed invariant must fail assertManagedSecretUnitRender.
	broken := posCoordAuth.Reader.Facts()
	broken["secret_process_env_admitted"] = false
	if err := assertManagedSecretUnitRender(ctx, engine, "negative_control", broken); err != nil {
		// Expected: with secret_process_env_admitted=false, KEY="$NAME" ./program is absent;
		// now verify that expecting KEY="$NAME" when secret_process_env_admitted=false fails.
		t.Fatalf("unexpected failure on valid negative-state render: %v", err)
	}
	if err := checkManagedSecretUnitText("negative_control", `KEY="$NAME" ./program`, false); err == nil {
		t.Fatal("negative control failed: checkManagedSecretUnitText accepted KEY=\"$NAME\" when secret_process_env_admitted=false")
	}
}

// TestWorkerEnvironmentSweepsCoverAllStockProfileClasses closes GAP-06 by
// verifying that hoststate.WorkerStates exercises ApprovalPosture, WebSearch,
// Vision, CommandExternalHidden, and TempState across every stock worker agent
// profile class beyond implementer and repo-researcher.
func TestWorkerEnvironmentSweepsCoverAllStockProfileClasses(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	domains, err := hoststate.DefaultSeedDomains()
	contractcheck.FailErr(t, "seed domains", err)
	workers, err := hoststate.WorkerStates(ctx)
	contractcheck.FailErr(t, "worker states", err)

	type coverage struct {
		approvals map[gate.Posture]bool
		vision    map[bool]bool
		extHidden map[bool]bool
		temps     map[hoststate.TempState]bool
	}
	byAgent := map[string]*coverage{}
	for _, ws := range workers {
		if ws.Excluded || ws.Overlay.ID != "stock" {
			continue
		}
		cov := byAgent[ws.AgentID]
		if cov == nil {
			cov = &coverage{
				approvals: map[gate.Posture]bool{},
				vision:    map[bool]bool{},
				extHidden: map[bool]bool{},
				temps:     map[hoststate.TempState]bool{},
			}
			byAgent[ws.AgentID] = cov
		}
		cov.approvals[ws.ApprovalPosture] = true
		cov.vision[ws.Vision] = true
		cov.extHidden[ws.CommandExternalHidden] = true
		cov.temps[ws.TempState] = true
	}

	allApprovals := gate.AllPostures()
	for _, ag := range domains.Overlays[0].WorkerAgents {
		cov := byAgent[ag.ID]
		if cov == nil {
			t.Errorf("stock worker agent %q has zero delivered states", ag.ID)
			continue
		}
		for _, app := range allApprovals {
			if !cov.approvals[app] {
				t.Errorf("stock worker agent %q missing ApprovalPosture=%s", ag.ID, app)
			}
		}
		for _, b := range []bool{false, true} {
			if !cov.vision[b] {
				t.Errorf("stock worker agent %q missing Vision=%t", ag.ID, b)
			}
			if !cov.extHidden[b] {
				t.Errorf("stock worker agent %q missing CommandExternalHidden=%t", ag.ID, b)
			}
		}
		for _, ts := range []hoststate.TempState{hoststate.TempNone, hoststate.TempScratchOnly} {
			if !cov.temps[ts] {
				t.Errorf("stock worker agent %q missing TempState=%s", ag.ID, ts)
			}
		}
	}
	if len(byAgent) < len(domains.Overlays[0].WorkerAgents) {
		t.Fatalf("covered %d stock worker agents, want %d", len(byAgent), len(domains.Overlays[0].WorkerAgents))
	}
	agentIDs := make([]string, 0, len(byAgent))
	for id := range byAgent {
		agentIDs = append(agentIDs, id)
	}
	slices.Sort(agentIDs)
	t.Logf("GAP-06 worker env sweep verified across %d stock agents: %v", len(agentIDs), agentIDs)
}

func assertManagedSecretUnitRender(ctx context.Context, engine interface {
	Render(context.Context, string, map[string]any) (string, error)
}, label string, facts map[string]any) error {
	rendered, err := engine.Render(ctx, "units/managed-secret-tools", facts)
	if err != nil {
		return fmt.Errorf("%s: render units/managed-secret-tools: %w", label, err)
	}
	envAdmitted, _ := facts["secret_process_env_admitted"].(bool)
	return checkManagedSecretUnitText(label, rendered, envAdmitted)
}

func checkManagedSecretUnitText(label, rendered string, envAdmitted bool) error {
	if strings.Contains(rendered, "command.env") || strings.Contains(rendered, "verify.env") {
		return fmt.Errorf("%s: forbidden command.env/verify.env in managed-secret-tools:\n%s", label, rendered)
	}
	hasInlineEnv := strings.Contains(rendered, `KEY="$NAME" ./program`)
	if hasInlineEnv != envAdmitted {
		return fmt.Errorf("%s: KEY=\"$NAME\" ./program present=%t, want secret_process_env_admitted=%t", label, hasInlineEnv, envAdmitted)
	}
	return nil
}

// The usage of a secret names every offered tool that takes one, and no other,
// over each combination of those tools and over real coordinator and worker turns.
func TestSecretUsageForTurnOfferedToolMatrix(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	domains, err := hoststate.DefaultSeedDomains()
	contractcheck.FailErr(t, "seed domains", err)

	takers := append(secretTakingTools(), ingestion.MCPToolPrefix+"fixture_inspect")
	for set := range 1 << len(takers) {
		offered := []string{"secret_generate"}
		for i, tool := range takers {
			if set&(1<<i) != 0 {
				offered = append(offered, tool)
			}
		}
		if err := checkSecretUsageForOffered(offered); err != nil {
			t.Error(err)
		}
	}

	coordSeeds := []struct {
		name    string
		mode    api.SessionMode
		posture api.SessionPosture
		loading hoststate.LoadingMode
	}{
		{"coord_agent_build_all", api.SessionModeAgent, api.SessionPostureBuild, hoststate.LoadingAllLoaded},
		{"coord_ask_build_floor", api.SessionModeAsk, api.SessionPostureBuild, hoststate.LoadingFloorOnly},
		{"coord_agent_spec_floor", api.SessionModeAgent, api.SessionPostureSpec, hoststate.LoadingFloorOnly},
	}
	for _, cs := range coordSeeds {
		for _, mcp := range domains.MCPStates {
			st, err := hoststate.ResolveCoordinatorSeed(domains, hoststate.CoordinatorSeed{
				OverlayIndex: 0, SessionMode: cs.mode, Posture: cs.posture,
				WorkflowState: hoststate.WorkflowAmbientIdle, RootTopology: hoststate.RootsSingleGit,
				Loading: cs.loading, WebSearch: true, ApprovalPosture: gate.PostureBalanced,
				TempState: hoststate.TempScratchOnly, MCPState: mcp,
				PythonHostClass: hoststate.PythonHostInstalledProject,
			})
			contractcheck.FailErr(t, "resolve "+cs.name, err)
			auth, err := hoststate.FreezeTurnAuthority(ctx, st)
			contractcheck.FailErr(t, "freeze "+cs.name, err)
			if err := checkSecretUsageForOffered(auth.Offered); err != nil {
				t.Errorf("%s with MCP %s: %v", cs.name, mcp, err)
			}
		}
	}

	workerSeeds := []struct {
		name       string
		agentID    string
		parentMode api.SessionMode
		posture    api.SessionPosture
		branch     hoststate.WorkerBranchView
	}{
		{"worker_impl_agent", "implementer", api.SessionModeAgent, api.SessionPostureBuild, hoststate.BranchIsolatedWorker},
		{"worker_researcher_ask", "repo-researcher", api.SessionModeAsk, api.SessionPostureSpec, hoststate.BranchMainGit},
	}
	for _, wsCase := range workerSeeds {
		ws, err := hoststate.ResolveWorkerSeed(ctx, domains, hoststate.WorkerSeed{
			OverlayIndex: 0, AgentID: wsCase.agentID, Posture: wsCase.posture,
			BranchView: wsCase.branch, RootCount: 1, Loading: hoststate.WorkerLoadingAllLoaded,
			ParentSessionMode: wsCase.parentMode, WebSearch: true, ApprovalPosture: gate.PostureBalanced,
			TempState: hoststate.TempNone, MCPState: hoststate.MCPNone,
			PythonHostClass: hoststate.PythonHostInstalledProject,
		})
		contractcheck.FailErr(t, "resolve "+wsCase.name, err)
		auth, err := hoststate.FreezeWorkerAuthority(ctx, ws)
		contractcheck.FailErr(t, "freeze "+wsCase.name, err)
		if err := checkSecretUsageForOffered(auth.Offered); err != nil {
			t.Errorf("%s: %v", wsCase.name, err)
		}
	}
}

// secretTakingTools are the native tools a turn can offer that take a secret.
func secretTakingTools() []string {
	return slices.DeleteFunc(toolcontract.ContractNames(), func(name string) bool {
		c, _ := toolcontract.Lookup(name)
		return !c.AcceptsSecretReferences() || toolcontract.IsCommandOperation(name)
	})
}

func checkSecretUsageForOffered(offered []string) error {
	var tctx tools.ToolContext
	tctx.Turn.TurnOfferedToolNames, tctx.Turn.TurnOfferedToolBindings = offered, map[string]string{}
	for _, name := range offered {
		if ingestion.IsMCPToolName(name) {
			tctx.Turn.TurnOfferedToolBindings[name] = tools.ToolSourceMCP + ":fixture"
		}
	}
	got := native.SecretUsageForTurn(tctx, "SERVICE_KEY")
	for _, name := range secretTakingTools() {
		if want := slices.Contains(offered, name); want != strings.Contains(got, "In "+name) {
			return fmt.Errorf("usage names %s=%t, want %t: %q", name, !want, want, got)
		}
	}
	if want := slices.ContainsFunc(offered, ingestion.IsMCPToolName); want != strings.Contains(got, ingestion.MCPToolPrefix) {
		return fmt.Errorf("usage names connected tools=%t, want %t: %q", !want, want, got)
	}
	return nil
}
