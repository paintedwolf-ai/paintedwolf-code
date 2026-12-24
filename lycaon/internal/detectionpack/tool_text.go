package detectionpack

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/ptyinput"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// CommandTextForTool projects command text for execution and secret matching.
func CommandTextForTool(tool string, args map[string]any) string {
	if len(args) == 0 {
		return ""
	}
	if lines, typed := typedLines(tool, args); typed {
		return strings.Join(lines, "\n")
	}
	return commandsurface.PrimaryCommandLine(args, nil)
}

// typedLines returns what a tool types into a running program, line by line.
func typedLines(tool string, args map[string]any) ([]string, bool) {
	contract, ok := toolcontract.Lookup(strings.TrimSpace(tool))
	if !ok || contract.KeystrokeArg == "" {
		return nil, false
	}
	typed, _ := args[contract.KeystrokeArg].(string)
	return ptyinput.DecodeLines(typed), true
}

// commandPlan returns the pipelines a call runs. Typed text leaves out those of
// lines that are settled: judged and run in an earlier call.
func commandPlan(call hitl.ActionInvocation) [][]string {
	lines, typed := typedLines(call.Tool, call.Args)
	if !typed {
		plan, _ := commandsurface.PlanGroups(call.Args)
		return plan
	}
	if call.Typed == nil {
		return typedPlan(lines)
	}
	var settled []string
	for _, line := range strings.Split(call.Typed.Settled, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			settled = append(settled, line)
		}
	}
	known, added := typedPlan(settled), typedPlan(lines[min(len(settled), len(lines)):])
	return slices.DeleteFunc(typedPlan(lines), func(group []string) bool {
		return containsGroup(known, group) && !containsGroup(added, group)
	})
}

// typedPlan reads typed lines as a whole and each on its own: the host does not
// know which program reads them, so a quote may or may not span lines.
func typedPlan(lines []string) [][]string {
	plan := textPlan(strings.Join(lines, "\n"))
	for _, line := range lines {
		for _, group := range textPlan(line) {
			if !containsGroup(plan, group) {
				plan = append(plan, group)
			}
		}
	}
	return plan
}

func containsGroup(plan [][]string, group []string) bool {
	return slices.ContainsFunc(plan, func(known []string) bool { return slices.Equal(known, group) })
}
