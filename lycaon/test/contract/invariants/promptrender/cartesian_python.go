package promptrender

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolsurface"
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
	if command == toolreach.Callable {
		for _, field := range []string{"code", "script", "module", "cwd", "args"} {
			if !toolschema.SchemaAcceptsField(auth.Schemas["python"], field) {
				sum.PythonRoutingViolations = append(sum.PythonRoutingViolations,
					fmt.Sprintf("%s: callable Python schema omitted %s", label, field))
			}
		}
	}
}

func runPythonRoutingMatrix(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) {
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
	boundaries := map[recipient]bool{}
	for _, cell := range cells {
		if cell.IsBoundary {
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
		for _, argv := range [][]string{{"python", "helper.py"}, {"python3", "helper.py"}, {"external", "--", "python3", "helper.py"}, {".venv/bin/python", "helper.py"}} {
			// The command handler only reaches this producer after it is
			// offered. The guard itself reads the already-frozen Python offer.
			want := key.python == toolreach.Callable && (argv[0] == "python" || argv[0] == "python3")
			if got := pythoncatalog.CheckBareInterpreterRouting(argv, key.python == toolreach.Callable); got.Blocked != want {
				sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, fmt.Sprintf("%s: Python routing for %q blocked=%t, want %t", cell.Label, argv, got.Blocked, want))
			}
		}
		if key.command != toolreach.Callable || key.python != toolreach.Callable {
			continue
		}
		routed[cell.Role] = true
		if cell.Mode == api.SessionModeAsk {
			askRouted[cell.Role] = true
		}
		checkPythonRecovery(ctx, h, cell, []string{"python"}, sum)

		if boundaries[rec] {
			continue
		}
		boundaries[rec] = true
		// Deliver the same stopped step to later projections of this
		// recipient. The rejection describes the original command turn.
		for _, tc := range []struct {
			name        string
			offered     []string
			deferred    []string
			narrowTool  string
			narrowField string
			calls       []string
		}{
			{"script-only Python", []string{"command", "python"}, nil, "python", "script", []string{"python"}},
			{"requestable Python", []string{"command", "request_tools"}, []string{"python"}, "", "", []string{"request_tools", "python"}},
			{"loader without need", []string{"command", "request_tools"}, []string{"python"}, "request_tools", "", nil},
			{"unavailable Python", []string{"command"}, nil, "", "", nil},
		} {
			projected := cell
			projected.Label += "/" + tc.name
			schemas := make(map[string]map[string]any)
			for _, name := range slices.Concat(tc.offered, tc.deferred) {
				meta, _ := s.Schemas.ToolMeta(name)
				schemas[name] = meta.ArgsSchema
			}
			if tc.narrowTool != "" {
				schema := maps.Clone(schemas[tc.narrowTool])
				props := map[string]any{}
				if tc.narrowField != "" {
					full, _ := schema["properties"].(map[string]any)
					props[tc.narrowField] = full[tc.narrowField]
				}
				schema["properties"] = props
				schema["additionalProperties"] = false
				delete(schema, "required")
				schemas[tc.narrowTool] = schema
			}
			projected.Reach = toolreach.Freeze(tc.offered, toolsurface.Compile(tc.offered, tc.deferred)).
				WithProgramTable(cell.Auth.ProgramTable).WithSchemas(schemas)
			checkPythonRecovery(ctx, h, projected, tc.calls, sum)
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

func checkPythonRecovery(ctx context.Context, h *oarproducers.Harness, cell oarproducers.AuthCell, wantTools []string, sum *CartesianSummary) {
	sum.markCase("Python recovery: " + cell.Label)
	obs := h.ObserveRejectedTool(ctx, cell, "command", map[string]any{"command": "python3 helper.py"}, &toolrejection.ToolReject{
		Code: pythoncatalog.RoutingCodePythonToolRequired,
		Data: map[string]any{"command": "python3", "source_line": 1, "source_column": 1},
	})
	var tools []string
	for _, call := range obs.NextCalls {
		tools = append(tools, call.Tool)
		if call.Tool == "request_tools" && call.Args["need"] != "python" {
			sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, cell.Label+": Python recovery requested the wrong tool")
		}
		if !strings.Contains(obs.HostActions, call.Text()) {
			sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, cell.Label+": Python recovery text omitted "+call.Text())
		}
	}
	if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || !slices.Equal(tools, wantTools) {
		sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, fmt.Sprintf("%s: Python recovery kind=%s calls=%v, want policy rule calls %v", cell.Label, obs.Kind, tools, wantTools))
	}
	if !strings.Contains(obs.Historical, "Bare python3 launch at 1:1 stopped before startup.") ||
		!strings.Contains(obs.HostActions, "Earlier completed operations remain authoritative.") {
		sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, cell.Label+": Python recovery lost the stopped step or earlier effects")
	}
	if len(wantTools) == 0 && !strings.Contains(obs.HostActions, "cannot be resumed with the tools available here") {
		sum.PythonRoutingViolations = append(sum.PythonRoutingViolations, cell.Label+": Python recovery omitted the unavailable-route guidance")
	}
}
