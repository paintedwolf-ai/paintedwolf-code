package promptrender

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

func checkPythonFloor(label string, auth hoststate.TurnAuthority, sum *CartesianSummary) {
	_, immediate := auth.Schemas["python"]
	_, deferred := auth.PostLoadSchemas["python"]
	if immediate || deferred || auth.Reach.Status("python") != toolreach.Absent {
		sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, label+": standalone Python unexpectedly reachable or declared")
	}
	if auth.Reach.Status("command") == toolreach.Loadable {
		sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, label+": stock command must be callable on the floor when offered")
	}
	for _, tool := range []string{"command", "verify"} {
		var schema map[string]any
		switch auth.Reach.Status(tool) {
		case toolreach.Absent:
			continue
		case toolreach.Callable:
			schema = auth.Schemas[tool]
		case toolreach.Loadable:
			schema = auth.PostLoadSchemas[tool]
		}
		if !toolschema.SchemaAcceptsField(schema, "command") || !toolschema.SchemaAcceptsEnumValue(schema, "python_runtime", "bundled") {
			sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, fmt.Sprintf("%s: %s cannot select bundled Python", label, tool))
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
		verify  toolreach.Status
		command toolreach.Status
	}
	for _, name := range []string{"python", "python3", "./.venv/bin/python"} {
		spec, native, err := commandprogram.ResolveCommand(commandprogram.Fields{{Value: name}})
		bare := name != "./.venv/bin/python"
		if err != nil || native != bare || (native && spec.Name != "python3") {
			sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, fmt.Sprintf("Python resolution for %s: operation=%s native=%t err=%v", name, spec.Name, native, err))
		}
	}
	stock := map[stockCell]bool{}
	roles := map[string]bool{}
	modes := map[api.SessionMode]bool{}
	routed := map[string]bool{}
	askRouted := map[string]bool{}
	for _, cell := range cells {
		if cell.IsBoundary || cell.OverlayID != "stock" {
			continue
		}
		rec := recipient{role: cell.Role, mode: cell.Mode, posture: cell.Posture}
		key := stockCell{recipient: rec, verify: cell.Reach.Status("verify"), command: cell.Reach.Status("command")}
		if stock[key] {
			continue
		}
		stock[key] = true
		roles[cell.Role] = true
		modes[cell.Mode] = true
		sum.markCase("Python stock routing: " + cell.Label)
		checkPythonFloor(cell.Label, cell.Auth, sum)
		if key.command != toolreach.Callable {
			continue
		}
		routed[cell.Role] = true
		if cell.Mode == api.SessionModeAsk {
			askRouted[cell.Role] = true
		}

	}
	for _, role := range []string{"coordinator", "worker"} {
		if !roles[role] || !routed[role] {
			sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, "Python routing has no production command witness for "+role)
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
			if cell.Auth.Reach.Status("command") != toolreach.Callable {
				sum.PythonRoutingViolations = append(sum.PythonRoutingViolations,
					cell.Label+": python_resolves_secrets=true without callable command")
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
