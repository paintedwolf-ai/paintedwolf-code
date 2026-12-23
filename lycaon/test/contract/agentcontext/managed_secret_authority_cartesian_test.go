package contract

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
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
	}
	workerCases := []workerCase{
		{"impl_on_branch_full", "implementer", api.SessionModeAgent, api.SessionPostureBuild, hoststate.BranchIsolatedWorker, hoststate.PythonHostInstalledProject, true, true},
		{"impl_on_branch_no_resolver", "implementer", api.SessionModeAgent, api.SessionPostureBuild, hoststate.BranchIsolatedWorker, hoststate.PythonHostNoResolver, false, true},
		{"impl_on_branch_no_runtime", "implementer", api.SessionModeAgent, api.SessionPostureBuild, hoststate.BranchIsolatedWorker, hoststate.PythonHostNoRuntime, false, true},
		{"impl_on_branch_unavailable", "implementer", api.SessionModeAgent, api.SessionPostureBuild, hoststate.BranchIsolatedWorker, hoststate.PythonHostUnavailable, false, true},
		{"impl_on_branch_no_project", "implementer", api.SessionModeAgent, api.SessionPostureBuild, hoststate.BranchIsolatedWorker, hoststate.PythonHostNoProject, false, true},
		{"impl_main_branch_full", "implementer", api.SessionModeAgent, api.SessionPostureBuild, hoststate.BranchMainGit, hoststate.PythonHostInstalledProject, false, true},
		{"researcher_ask_full", "repo-researcher", api.SessionModeAsk, api.SessionPostureSpec, hoststate.BranchMainGit, hoststate.PythonHostInstalledProject, false, false},
	}

	var posWorkerAuth, negWorkerAuth hoststate.TurnAuthority
	for _, tc := range workerCases {
		ws, err := hoststate.ResolveWorkerSeed(ctx, domains, hoststate.WorkerSeed{
			OverlayIndex:      0,
			AgentID:           tc.agentID,
			Posture:           tc.posture,
			BranchView:        tc.branch,
			RootCount:         1,
			Loading:           hoststate.WorkerLoadingAllLoaded,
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

// TestSecretUsageForTurnOfferedToolMatrix closes GAP-12 by verifying
// native.SecretUsageForTurn across both explicit offered-tool combinations
// (command, verify, terminal_open, terminal_send, python, arg tools) and real
// production FreezeTurnAuthority / FreezeWorkerAuthority turns (Agent, Ask,
// mutating and read-only workers), plus a negative control proving broken
// secret-usage disclosure fails the gate.
func TestSecretUsageForTurnOfferedToolMatrix(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	domains, err := hoststate.DefaultSeedDomains()
	contractcheck.FailErr(t, "seed domains", err)

	// Load the authoritative full retired-tool inventory (unfiltered) and the
	// independent public tool schema directory so retained internal operations
	// (present in toolcontract, absent from public schemas) are distinguished
	// from callable public tools without weakening the retirement inventory.
	retiredTools := loadRetiredToolNames(t)
	if len(retiredTools) == 0 {
		t.Fatal("retirement catalog has no retired tools")
	}
	publicSchemas := loadPublicToolSchemas(t)
	for _, retired := range retiredTools {
		if publicSchemas[retired] {
			t.Errorf("retired tool %q unexpectedly has a public schema", retired)
		}
	}

	programTools := toolcontract.ClassMembers(toolcontract.ClassProgramExecution)
	if len(programTools) == 0 {
		t.Fatal("catalog has no ClassProgramExecution tools")
	}
	var internalSecretOps []string
	for _, name := range toolcontract.ContractNames() {
		c, ok := toolcontract.Lookup(name)
		if ok && (c.SecretReferenceSurface.IsFile() || c.SecretReferenceSurface == toolcontract.SecretSurfaceHTTPRequest) && !publicSchemas[name] {
			internalSecretOps = append(internalSecretOps, name)
		}
	}
	if len(internalSecretOps) == 0 {
		t.Fatal("expected at least one retained internal secret-surface operation for contrast")
	}
	// Pick a retired tool with no toolcontract entry to test retired-input rejection.
	var retiredUncontracted string
	for _, retired := range retiredTools {
		if _, ok := toolcontract.Lookup(retired); !ok {
			retiredUncontracted = retired
			break
		}
	}
	if retiredUncontracted == "" {
		t.Fatal("expected at least one retired tool absent from toolcontract")
	}

	// 1. Explicit offered-tool matrix covering single, mixed, unavailable,
	// and retired inputs against structured authority and delivered executable tokens.
	explicitCases := []struct {
		name             string
		offered          []string
		variable         string
		checkFullRetired bool
	}{
		{"verify_only", []string{"verify", "secret_generate"}, "API_TOKEN", true},
		{"command_and_verify", append(append([]string(nil), programTools...), "secret_generate"), "API_TOKEN", true},
		{"terminal_open_named", []string{toolcontract.ToolTerminalOpen, "secret_generate"}, "API_TOKEN", true},
		{"terminal_open_default_key", []string{toolcontract.ToolTerminalOpen, "secret_generate"}, "", true},
		{"terminal_send_only", []string{toolcontract.ToolTerminalSend, "secret_generate"}, "API_TOKEN", true},
		{"terminal_open_and_send", []string{toolcontract.ToolTerminalOpen, toolcontract.ToolTerminalSend, "secret_generate"}, "API_TOKEN", true},
		{"mixed_program_and_terminal", []string{programTools[0], toolcontract.ToolTerminalOpen, "secret_generate"}, "API_TOKEN", true},
		{"unavailable_python_only", []string{"python", "secret_generate"}, "API_TOKEN", true},
		{"unavailable_empty_offered", []string{}, "API_TOKEN", true},
		{"retired_only", []string{retiredUncontracted, "secret_generate"}, "API_TOKEN", true},
		{"mixed_program_and_retired", []string{"python", programTools[0], retiredUncontracted, "secret_generate"}, "API_TOKEN", true},
		// Contrast: internal operation declarations have no public schema and are
		// never offered on real turns; only an explicit synthetic offer activates them.
		{"internal_op_synthetic_offer", []string{internalSecretOps[0], "secret_generate"}, "API_TOKEN", false},
	}
	for _, tc := range explicitCases {
		var tctx tools.ToolContext
		tctx.Turn.TurnOfferedToolNames = tc.offered
		channels := native.SecretChannelsForTurn(tctx)
		got := native.SecretUsageForTurn(tctx, tc.variable)
		if err := checkSecretUsageForOffered(tc.name, tc.offered, tc.variable, channels, got, retiredTools, tc.checkFullRetired); err != nil {
			t.Error(err)
		}
	}

	// Empty ToolContext (TurnOfferedToolNames == nil) freezes to an empty
	// reachable set (no channels available, proving an internal declaration alone
	// grants no public channel).
	var emptyCtx tools.ToolContext
	if ch := native.SecretChannelsForTurn(emptyCtx); !ch.Known || len(ch.ProgramTools) != 0 || ch.TerminalOpen || ch.TerminalSend || len(ch.ArgumentTools) != 0 {
		t.Fatalf("empty turn reach channels = %+v, want Known=true with zero channels", ch)
	}
	if err := checkSecretUsageForOffered("empty_turn_context", nil, "API_TOKEN", native.SecretChannelsForTurn(emptyCtx), native.SecretUsageForTurn(emptyCtx, "API_TOKEN"), retiredTools, true); err != nil {
		t.Error(err)
	}

	// 2. Real production coordinator and worker turns (Agent, Ask, mutating, read-only).
	// Every real frozen turn must satisfy the FULL unfiltered retired inventory
	// (proving retained internal operations like write/http_request grant no
	// public channel on any real turn while real allowed channels still work).
	sawLivePublicChannel := false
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
		st, err := hoststate.ResolveCoordinatorSeed(domains, hoststate.CoordinatorSeed{
			OverlayIndex: 0, SessionMode: cs.mode, Posture: cs.posture,
			WorkflowState: hoststate.WorkflowAmbientIdle, RootTopology: hoststate.RootsSingleGit,
			Loading: cs.loading, WebSearch: true, ApprovalPosture: gate.PostureBalanced,
			TempState: hoststate.TempScratchOnly, MCPState: hoststate.MCPNone,
			PythonHostClass: hoststate.PythonHostInstalledProject,
		})
		contractcheck.FailErr(t, "resolve "+cs.name, err)
		auth, err := hoststate.FreezeTurnAuthority(ctx, st)
		contractcheck.FailErr(t, "freeze "+cs.name, err)
		for _, retired := range retiredTools {
			if slices.Contains(auth.Offered, retired) {
				t.Errorf("%s: real frozen turn offered retired tool %q", cs.name, retired)
			}
		}
		var tctx tools.ToolContext
		tctx.Turn.TurnOfferedToolNames = auth.Offered
		channels := native.SecretChannelsForTurn(tctx)
		if len(channels.ProgramTools) > 0 || channels.TerminalOpen || channels.TerminalSend {
			sawLivePublicChannel = true
		}
		got := native.SecretUsageForTurn(tctx, "SERVICE_KEY")
		if err := checkSecretUsageForOffered(cs.name, auth.Offered, "SERVICE_KEY", channels, got, retiredTools, true); err != nil {
			t.Error(err)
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
		for _, retired := range retiredTools {
			if slices.Contains(auth.Offered, retired) {
				t.Errorf("%s: real frozen turn offered retired tool %q", wsCase.name, retired)
			}
		}
		var tctx tools.ToolContext
		tctx.Turn.TurnOfferedToolNames = auth.Offered
		channels := native.SecretChannelsForTurn(tctx)
		if len(channels.ProgramTools) > 0 || channels.TerminalOpen || channels.TerminalSend {
			sawLivePublicChannel = true
		}
		got := native.SecretUsageForTurn(tctx, "SERVICE_KEY")
		if err := checkSecretUsageForOffered(wsCase.name, auth.Offered, "SERVICE_KEY", channels, got, retiredTools, true); err != nil {
			t.Error(err)
		}
	}
	if !sawLivePublicChannel {
		t.Fatal("expected at least one real frozen turn to expose a live public secret channel")
	}

	// 3. Negative controls: naming an unoffered tool identifier, omitting the
	// executable "$VAR" token when a program tool is offered, or leaking a
	// retired/internal tool into structured channels must fail.
	negUnofferedCh := native.SecretUsageChannels{Known: true}
	if err := checkSecretUsageForOffered("neg_unoffered_terminal", []string{"python", "secret_generate"}, "API_TOKEN", negUnofferedCh,
		toolcontract.ToolTerminalOpen, retiredTools, true); err == nil {
		t.Fatal("negative control failed: checkSecretUsageForOffered accepted unoffered terminal_open")
	}
	negCmdCh := native.SecretUsageChannels{Known: true, ProgramTools: []string{programTools[0]}}
	if err := checkSecretUsageForOffered("neg_missing_var", []string{programTools[0], "secret_generate"}, "API_TOKEN", negCmdCh,
		programTools[0], retiredTools, true); err == nil {
		t.Fatal("negative control failed: checkSecretUsageForOffered accepted missing $API_TOKEN when command is offered")
	}
	negRetiredLeakCh := native.SecretUsageChannels{Known: true, ProgramTools: []string{programTools[0]}, ArgumentTools: []string{internalSecretOps[0]}}
	if err := checkSecretUsageForOffered("neg_retired_channel_leak", []string{programTools[0], "secret_generate"}, "API_TOKEN", negRetiredLeakCh,
		fmt.Sprintf(`%s "$API_TOKEN"`, programTools[0]), retiredTools, true); err == nil {
		t.Fatal("negative control failed: checkSecretUsageForOffered accepted leaked internal/retired ArgumentTools")
	}
}

func loadRetiredToolNames(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(contractcheck.RepoRoot(t), "schemas", "agent-public-retirements.json"))
	contractcheck.FailErr(t, "read retirement catalog", err)
	var catalog struct {
		Vocabularies struct {
			Tools map[string]json.RawMessage `json:"tools"`
		} `json:"vocabularies"`
	}
	contractcheck.FailErr(t, "decode retirement catalog", json.Unmarshal(raw, &catalog))
	names := make([]string, 0, len(catalog.Vocabularies.Tools))
	for name := range catalog.Vocabularies.Tools {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func loadPublicToolSchemas(t *testing.T) map[string]bool {
	t.Helper()
	dir := filepath.Join(contractcheck.RepoRoot(t), "lycaon", "config", "packs", "painted-wolf", "platform", "tools", "schemas")
	entries, err := os.ReadDir(dir)
	contractcheck.FailErr(t, "read public tool schemas dir", err)
	out := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		out[strings.TrimSuffix(entry.Name(), ".yaml")] = true
	}
	return out
}

func hasIdentifierToken(s, ident string) bool {
	if ident == "" {
		return false
	}
	isIdentChar := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
	}
	for start := 0; start < len(s); {
		idx := strings.Index(s[start:], ident)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(ident)
		leftOK := pos == 0 || !isIdentChar(s[pos-1])
		rightOK := end == len(s) || !isIdentChar(s[end])
		if leftOK && rightOK {
			return true
		}
		start = pos + 1
	}
	return false
}

func checkSecretUsageForOffered(label string, offered []string, variable string, channels native.SecretUsageChannels, got string, retiredTools []string, checkFullRetired bool) error {
	has := func(name string) bool { return slices.Contains(offered, name) }
	if !channels.Known {
		return fmt.Errorf("%s: expected Known=true channels for explicit offered set %v", label, offered)
	}
	if strings.TrimSpace(got) == "" {
		return fmt.Errorf("%s: empty delivered secret usage", label)
	}

	// 1. Verify structured channel authority against toolcontract surface classes.
	var wantProgram []string
	for _, name := range toolcontract.ClassMembers(toolcontract.ClassProgramExecution) {
		if has(name) {
			wantProgram = append(wantProgram, name)
		}
	}
	wantTermOpen := has(toolcontract.ToolTerminalOpen)
	wantTermSend := has(toolcontract.ToolTerminalSend)
	var wantArgTools []string
	for _, name := range toolcontract.ContractNames() {
		c, ok := toolcontract.Lookup(name)
		if ok && (c.SecretReferenceSurface.IsFile() || c.SecretReferenceSurface == toolcontract.SecretSurfaceHTTPRequest) && has(name) {
			wantArgTools = append(wantArgTools, name)
		}
	}
	if !slices.Equal(channels.ProgramTools, wantProgram) {
		return fmt.Errorf("%s: structured ProgramTools=%v, want %v", label, channels.ProgramTools, wantProgram)
	}
	if channels.TerminalOpen != wantTermOpen || channels.TerminalSend != wantTermSend {
		return fmt.Errorf("%s: structured terminal=(open:%t,send:%t), want (open:%t,send:%t)", label, channels.TerminalOpen, channels.TerminalSend, wantTermOpen, wantTermSend)
	}
	if !slices.Equal(channels.ArgumentTools, wantArgTools) {
		return fmt.Errorf("%s: structured ArgumentTools=%v, want %v", label, channels.ArgumentTools, wantArgTools)
	}
	if checkFullRetired {
		for _, retired := range retiredTools {
			if slices.Contains(channels.ProgramTools, retired) || slices.Contains(channels.ArgumentTools, retired) {
				return fmt.Errorf("%s: retired tool %q leaked into structured secret channels %+v", label, retired, channels)
			}
		}
	}

	// 2. Verify delivered executable values and tool identifiers (no English phrasing).
	for _, name := range toolcontract.ClassMembers(toolcontract.ClassProgramExecution) {
		offeredTool := has(name)
		if variable != "" && offeredTool && !hasIdentifierToken(got, name) {
			return fmt.Errorf("%s: missing offered program tool identifier %q in %q", label, name, got)
		}
		if !offeredTool && !wantTermOpen && hasIdentifierToken(got, name) {
			return fmt.Errorf("%s: unoffered program tool identifier %q appeared in %q", label, name, got)
		}
	}
	if variable != "" && len(wantProgram) > 0 {
		if !strings.Contains(got, fmt.Sprintf(`"$%s"`, variable)) {
			return fmt.Errorf("%s: missing executable token \"$%s\" for program tools %v in %q", label, variable, wantProgram, got)
		}
	} else if !wantTermOpen && variable != "" && strings.Contains(got, `"$`+variable+`"`) {
		return fmt.Errorf("%s: unexpected executable token \"$%s\" with no program tool in %q", label, variable, got)
	}
	if wantTermOpen {
		envKey := variable
		if envKey == "" {
			envKey = "ADMIN_PASSWORD"
		}
		if !strings.Contains(got, fmt.Sprintf(`%q`, envKey)) {
			return fmt.Errorf("%s: missing terminal_open env key %q in %q", label, envKey, got)
		}
	}
	if wantTermOpen != hasIdentifierToken(got, toolcontract.ToolTerminalOpen) {
		return fmt.Errorf("%s: %s identifier=%t, want %t in %q", label, toolcontract.ToolTerminalOpen, hasIdentifierToken(got, toolcontract.ToolTerminalOpen), wantTermOpen, got)
	}
	wantTermSendIdent := !wantTermOpen && wantTermSend
	if wantTermSendIdent != hasIdentifierToken(got, toolcontract.ToolTerminalSend) {
		return fmt.Errorf("%s: %s identifier=%t, want %t in %q", label, toolcontract.ToolTerminalSend, hasIdentifierToken(got, toolcontract.ToolTerminalSend), wantTermSendIdent, got)
	}
	return nil
}
