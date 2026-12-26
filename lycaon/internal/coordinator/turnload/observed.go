package turnload

// ObservedKind is the kind a turn had, read from the tools it called and
// whether its calls changed files: what the agent did, never what it said.
func ObservedKind(called []string, changedFiles bool) string {
	if len(called) == 0 {
		return KindAnswerOnly
	}
	set := make(map[string]bool, len(called))
	for _, name := range called {
		set[name] = true
	}
	switch {
	case set["task"] || set["instruct_worker"]:
		return KindDelegate
	case changedFiles:
		return KindChange
	case set["command"] || set["verify"] || set["terminal_open"]:
		return KindRun
	default:
		return KindInspect
	}
}
