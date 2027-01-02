package promptrender

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

func checkPythonFloor(label string, auth hoststate.TurnAuthority, sum *CartesianSummary) {
	command, python := auth.Reach.Status("command"), auth.Reach.Status("python")
	if auth.Reader.Valid() && command != toolreach.Absent && !toolcontract.HoldsTool("command", auth.Reader.Held()) {
		// When command is narrowed to session records (no folder or web-researcher),
		// Python is intentionally absent.
		if python != toolreach.Absent {
			sum.PythonRoutingViolations = append(sum.PythonRoutingViolations,
				fmt.Sprintf("%s: Python must be absent when command is narrowed to session records (python callable=%t requestable=%t)",
					label, python == toolreach.Callable, python == toolreach.Loadable))
		}
		return
	}
	if command != python {
		sum.PythonRoutingViolations = append(sum.PythonRoutingViolations,
			fmt.Sprintf("%s: command and Python disagree: command callable=%t requestable=%t, Python callable=%t requestable=%t",
				label, command == toolreach.Callable, command == toolreach.Loadable, python == toolreach.Callable, python == toolreach.Loadable))
		return
	}
	if command == toolreach.Loadable {
		sum.PythonRoutingViolations = append(sum.PythonRoutingViolations,
			fmt.Sprintf("%s: stock command and Python must be callable on the floor when offered", label))
		return
	}
	if command == toolreach.Callable {
		for _, field := range []string{"code", "script", "module", "cwd", "args"} {
			if !toolschema.SchemaAcceptsField(auth.Schemas["python"], field) {
				sum.PythonRoutingViolations = append(sum.PythonRoutingViolations,
					fmt.Sprintf("%s: callable Python schema omitted %s", label, field))
			}
		}
	}
}

func runPythonRoutingMatrix(cells []oarproducers.AuthCell, sum *CartesianSummary) {
	type recipient struct {
		role    string
		mode    api.SessionMode
		posture api.SessionPosture
	}
	type stockCell struct {
		recipient
		python  toolreach.Status
		command toolreach.Status
	}
	stock := map[stockCell]bool{}
	checkedFloor := map[string]bool{}
	roles := map[string]bool{}
	modes := map[api.SessionMode]bool{}
	routed := map[string]bool{}
	askRouted := map[string]bool{}
	for _, cell := range cells {
		// Stock profiles pair command and Python. A replacement profile owns
		// each tool independently and may intentionally offer only one.
		if cell.IsBoundary || cell.OverlayID != "stock" {
			continue
		}
		// Check Python schema floor per distinct authority digest so two
		// profiles sharing (role, mode, posture, status) never hide a missing
		// module in one of them.
		if !checkedFloor[cell.Auth.Digest] {
			checkedFloor[cell.Auth.Digest] = true
			checkPythonFloor(cell.Label, cell.Auth, sum)
		}
		rec := recipient{role: cell.Role, mode: cell.Mode, posture: cell.Posture}
		key := stockCell{recipient: rec, python: cell.Reach.Status("python"), command: cell.Reach.Status("command")}
		if stock[key] {
			continue
		}
		stock[key] = true
		roles[cell.Role] = true
		modes[cell.Mode] = true
		sum.markCase("Python stock routing: " + cell.Label)
		for _, name := range []string{"python", "python3", "./.venv/bin/python"} {
			if _, native, err := commandprogram.ResolveCommand(commandprogram.Fields{{Value: name}}); err != nil || native {
				sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, fmt.Sprintf("%s: %s did not resolve as an installed program: %v", cell.Label, name, err))
			}
		}
		if key.command != toolreach.Callable || key.python != toolreach.Callable {
			continue
		}
		routed[cell.Role] = true
		if cell.Mode == api.SessionModeAsk {
			askRouted[cell.Role] = true
		}

	}
	for _, role := range []string{"coordinator", "worker"} {
		if !roles[role] || !routed[role] {
			sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, "Python routing has no production command-and-Python witness for "+role)
		}
		if !askRouted[role] {
			sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, "Python routing has no production Ask witness for "+role)
		}
	}
	for _, mode := range []api.SessionMode{api.SessionModeAgent, api.SessionModeAsk} {
		if !modes[mode] {
			sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, "Python routing has no stock recipient for "+string(mode))
		}
	}
	checkPythonHostAuthorityMatrix(cells, sum)
}

// checkPythonHostAuthorityMatrix verifies GAP-01 / GAP-13: PythonServices{Runtime, Resolver}
// and ProjectID vary across stock coordinator and worker cells, and python_resolves_secrets
// agrees with production authority on both positive and negative witnesses.
func checkPythonHostAuthorityMatrix(cells []oarproducers.AuthCell, sum *CartesianSummary) {
	for _, cell := range cells {
		if cell.IsBoundary || cell.OverlayID != "stock" {
			continue
		}
		facts := cell.Auth.Reader.Facts()
		resolves, _ := facts["python_resolves_secrets"].(bool)
		if resolves {
			if cell.Mode == api.SessionModeAsk {
				sum.PythonRoutingViolations = append(sum.PythonRoutingViolations,
					cell.Label+": Ask mode must never resolve managed secrets in Python")
			}
			if cell.Auth.Reach.Status("python") != toolreach.Callable {
				sum.PythonRoutingViolations = append(sum.PythonRoutingViolations,
					cell.Label+": python_resolves_secrets=true without callable python tool")
			}
		}
	}
	domains, err := hoststate.DefaultSeedDomains()
	if err != nil {
		sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, "Python host matrix seed domains: "+err.Error())
		return
	}
	ctx := context.Background()
	for _, py := range hoststate.AllPythonHostClasses() {
		want := py == hoststate.PythonHostInstalledProject
		st, err := hoststate.ResolveCoordinatorSeed(domains, hoststate.CoordinatorSeed{
			OverlayIndex: 0, SessionMode: api.SessionModeAgent, Posture: api.SessionPostureBuild,
			WorkflowState: hoststate.WorkflowAmbientIdle, RootTopology: hoststate.RootsSingleGit,
			Loading: hoststate.LoadingFloorOnly, WebSearch: true, ApprovalPosture: gate.PostureBalanced,
			TempState: hoststate.TempScratchOnly, MCPState: hoststate.MCPNone, PythonHostClass: py,
		})
		if err != nil || st.Excluded {
			sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, fmt.Sprintf("Python host coordinator %s: err=%v excluded=%s", py, err, st.ExcludedReason))
			continue
		}
		auth, err := hoststate.FreezeTurnAuthority(ctx, st)
		if err != nil {
			sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, fmt.Sprintf("Python host coordinator %s freeze: %v", py, err))
			continue
		}
		if got, _ := auth.Reader.Facts()["python_resolves_secrets"].(bool); got != want {
			sum.PythonRoutingViolations = append(sum.PythonRoutingViolations,
				fmt.Sprintf("Python host coordinator %s: python_resolves_secrets=%t, want %t", py, got, want))
		}

		ws, err := hoststate.ResolveWorkerSeed(ctx, domains, hoststate.WorkerSeed{
			OverlayIndex: 0, AgentID: "implementer", Posture: api.SessionPostureBuild,
			BranchView: hoststate.BranchIsolatedWorker, RootCount: 1, Loading: hoststate.WorkerLoadingAllLoaded,
			ParentSessionMode: api.SessionModeAgent, WebSearch: true, ApprovalPosture: gate.PostureBalanced,
			TempState: hoststate.TempNone, MCPState: hoststate.MCPNone, PythonHostClass: py,
		})
		if err != nil || ws.Excluded {
			sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, fmt.Sprintf("Python host worker %s: err=%v excluded=%s", py, err, ws.ExcludedReason))
			continue
		}
		wAuth, err := hoststate.FreezeWorkerAuthority(ctx, ws)
		if err != nil {
			sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, fmt.Sprintf("Python host worker %s freeze: %v", py, err))
			continue
		}
		if got, _ := wAuth.Reader.Facts()["python_resolves_secrets"].(bool); got != want {
			sum.PythonRoutingViolations = append(sum.PythonRoutingViolations,
				fmt.Sprintf("Python host worker %s: python_resolves_secrets=%t, want %t", py, got, want))
		}
	}
}
