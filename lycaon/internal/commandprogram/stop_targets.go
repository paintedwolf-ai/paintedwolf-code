package commandprogram

import "strconv"

// StopTarget is one running program a stop names: a job by its handle, or a
// process by its kernel instance. The instance tells a reused number apart.
type StopTarget struct {
	Handle   string
	PID      int
	Instance string
	// CommandLine is what a person reads.
	CommandLine string
}

const stopTargetsArgument = "stop_targets"

// putStopTargets records the targets the owner bound. An empty list records
// that nothing is left to stop.
func putStopTargets(args map[string]any, targets []StopTarget) {
	if targets == nil {
		return
	}
	values := make([]any, len(targets))
	for i, target := range targets {
		value := map[string]any{"command_line": target.CommandLine}
		if target.Handle != "" {
			value["job"] = target.Handle
		} else {
			value["pid"], value["instance"] = strconv.Itoa(target.PID), target.Instance
		}
		values[i] = value
	}
	args[stopTargetsArgument] = values
}

// StopTargetLines returns the command lines of the programs a reviewed stop
// names. present is false for an action that is not a bound stop.
func StopTargetLines(args map[string]any) (lines []string, present bool) {
	values, present := args[stopTargetsArgument].([]any)
	for _, value := range values {
		target, _ := value.(map[string]any)
		line, _ := target["command_line"].(string)
		lines = append(lines, line)
	}
	return lines, present
}
