package contract

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/editorturn"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/toolfixture"
)

// The scope must reach the compiled contract, and a call from the wrong shape
// must land on a structured reject rather than a bare error.
func TestSessionScopedToolsCompileAndRejectByCode(t *testing.T) {
	t.Parallel()
	cfg, err := nativemanifest.Load()
	contractcheck.FailErr(t, "nativemanifest.Load", err)
	if len(cfg.SessionScope) == 0 {
		t.Fatal("session_scope is empty; the host would offer every tool in both session shapes")
	}
	hints, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "LoadHintConfigStock", err)

	for tool, scope := range cfg.SessionScope {
		contract, ok := toolcontract.Lookup(tool)
		if !ok {
			t.Errorf("%s: declares session_scope but has no compiled contract", tool)
			continue
		}
		if string(contract.SessionScope) != scope {
			t.Errorf("%s: contract scope %q != manifest %q — run ./task codegen:native-tool-contracts",
				tool, contract.SessionScope, scope)
			continue
		}
		worker := scope == string(toolcontract.SessionScopeWorkerChild)
		if !contract.AdmitsSession(worker) {
			t.Errorf("%s: scope %q refuses its declared session shape (worker=%v)", tool, scope, worker)
		}
		if contract.AdmitsSession(!worker) {
			t.Errorf("%s: scope %q admits the opposite session shape (worker=%v)", tool, scope, !worker)
		}
		if !outOfScopeRejectSelects(hints, tool, scope) {
			t.Errorf("%s: out-of-scope reject code does not select it; an out-of-scope call would "+
				"refuse with a bare error and no branch", tool)
		}
	}
}

// outOfScopeRejectSelects reports whether the exact reject card the product
// emits for an out-of-scope call selects tool.
func outOfScopeRejectSelects(hints *guidance.HintConfig, tool, scope string) bool {
	if hints == nil {
		return false
	}
	var code string
	switch scope {
	case string(toolcontract.SessionScopeAddressed):
		code = policycode.OperationAddressedSessionOnly.String()
	case string(toolcontract.SessionScopeWorkerChild):
		switch tool {
		case "complete_leg":
			code = policycode.CompleteLegAddressedSession.String()
		case "request_decision":
			code = policycode.RequestDecisionAddressedSession.String()
		case "message_coordinator":
			code = policycode.MessageCoordinatorAddressedSession.String()
		default:
			return false
		}
	default:
		return false
	}
	entry, ok := hints.HintCodes[code]
	return ok && entry.Selects(code, tool, "") == nil
}

// A grant only bites in sessions the profile actually runs in. Granting a
// worker-scoped tool on a profile that never runs as a spawned child — or the
// reverse — is config that can never fire.
func TestSessionScopedGrantsCanFire(t *testing.T) {
	t.Parallel()
	cfg, err := nativemanifest.Load()
	contractcheck.FailErr(t, "nativemanifest.Load", err)
	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "LoadToolProfiles", err)
	worker, addressed := profilesBySessionShape(t)

	for _, profile := range profiles {
		for tool, granted := range profile.Tools {
			if !granted {
				continue
			}
			switch cfg.SessionScope[tool] {
			case string(toolcontract.SessionScopeWorkerChild):
				if !worker[profile.ID] {
					t.Errorf("%s grants %s (worker_child) but no agent binds that profile",
						profile.ID, tool)
				}
			case string(toolcontract.SessionScopeAddressed):
				if !addressed[profile.ID] {
					t.Errorf("%s grants %s (addressed_session) but no coordinator agent or editor preset binds that profile",
						profile.ID, tool)
				}
			}
		}
	}
}

// profilesBySessionShape splits profiles by the role each agent declares: a
// worker agent is spawned as a child, a coordinator agent and the editor presets
// bind the session the user addressed. A posture binds no profile.
func profilesBySessionShape(t *testing.T) (worker, addressed map[string]bool) {
	t.Helper()
	worker = map[string]bool{}
	addressed = map[string]bool{}

	agents := toolfixture.LoadBundledAgentRegistry(t)
	for _, agent := range agents.List() {
		id := agent.ToolProfile
		if id == "" {
			continue
		}
		for _, role := range agent.TopologyRoles {
			switch role {
			case agentdef.TopologyRoleWorker:
				worker[id] = true
			case agentdef.TopologyRoleCoordinator:
				addressed[id] = true
			}
		}
	}
	catalog := extpackstest.StockCatalog(t)
	view, err := catalogview.Build(t.Context(), filepath.Join(contractcheck.RepoRoot(t), "lycaon"), catalog)
	contractcheck.FailErr(t, "build stock view", err)
	for _, action := range view.Contributions.EditorActions() {
		boundary, ok := editorturn.PresetBoundaryFor(action.Execution.Preset)
		if !ok || boundary.ToolProfile == "" {
			t.Fatalf("editor action %s has no tool profile", action.ID)
		}
		addressed[boundary.ToolProfile] = true
	}
	if len(worker) == 0 || len(addressed) == 0 {
		t.Fatalf("no profiles resolved: worker=%v addressed=%v", sortedKeys(worker), sortedKeys(addressed))
	}
	return worker, addressed
}

// Every dispatchable worker must be able to return the closeout the host requests.
func TestWorkerProfilesOfferStructuredCompletion(t *testing.T) {
	t.Parallel()
	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "LoadToolProfiles", err)
	byID := map[string]sandbox.ToolProfile{}
	for _, profile := range profiles {
		byID[profile.ID] = profile
	}
	agents := toolfixture.LoadBundledAgentRegistry(t)
	checked := 0
	for _, agent := range agents.List() {
		if !slices.Contains(agent.TopologyRoles, agentdef.TopologyRoleWorker) {
			continue
		}
		checked++
		profile, ok := byID[agent.ToolProfile]
		if !ok {
			t.Errorf("worker %s has missing profile %s", agent.ID, agent.ToolProfile)
			continue
		}
		if !profile.ToolAllowed("complete_leg") || !profile.ToolSticky("complete_leg") {
			t.Errorf("worker %s cannot complete its leg through profile %s", agent.ID, profile.ID)
		}
	}
	if checked == 0 {
		t.Fatal("no worker profiles checked")
	}
}
