package detectionpack

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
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

// commandPlan returns the pipelines a call runs. The host does not know which
// program reads typed text, so a quote in it may or may not span lines: the text
// is read as a whole and each line also on its own.
func commandPlan(tool string, args map[string]any) [][]string {
	lines, typed := typedLines(tool, args)
	if !typed {
		plan, _ := commandsurface.PlanGroups(args)
		return plan
	}
	plan := textPlan(strings.Join(lines, "\n"))
	for _, line := range lines {
		for _, group := range textPlan(line) {
			if !slices.ContainsFunc(plan, func(known []string) bool { return slices.Equal(known, group) }) {
				plan = append(plan, group)
			}
		}
	}
	return plan
}
