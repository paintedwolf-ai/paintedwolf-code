package promptrender

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

func checkPythonFloor(label string, auth hoststate.TurnAuthority, sum *CartesianSummary) {
	command, python := auth.Reach.Status("command"), auth.Reach.Status("python")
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
		rec := recipient{role: cell.Role, mode: cell.Mode, posture: cell.Posture}
		key := stockCell{recipient: rec, python: cell.Reach.Status("python"), command: cell.Reach.Status("command")}
		if stock[key] {
			continue
		}
		stock[key] = true
		roles[cell.Role] = true
		modes[cell.Mode] = true
		sum.markCase("Python stock routing: " + cell.Label)
		checkPythonFloor(cell.Label, cell.Auth, sum)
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
}
