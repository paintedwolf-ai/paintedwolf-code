package tools

import "github.com/lycaon/lycaon/internal/toolcontract"

// Command capture modes; each runs the command alone in a host-owned session.
const (
	CommandTerminalCapture = "terminal_capture"
	CommandSnapshotCapture = "snapshot_capture"
)

// captureExclusiveArgs are the command arguments a capture cannot combine
// with: each routes streams or lifetime the capture session owns.
var captureExclusiveArgs = []string{CommandTerminalCapture, CommandSnapshotCapture, "progress_update", "pipeline", "stdin", "stdin_from", "stdout_to", "stderr_to", "background"}

// CommandRunsAsWritten reports a call whose words reach the program without
// expansion: a terminal, or a command's capture. A folder is reached there
// through cwd, not through a variable in the command.
func CommandRunsAsWritten(tool string, args map[string]any) bool {
	if !toolcontract.IsClass(tool, toolcontract.ClassCommandSurface) {
		return false
	}
	return !toolcontract.IsClass(tool, toolcontract.ClassProgramExecution) ||
		CommandArgSet(args, CommandTerminalCapture) || CommandArgSet(args, CommandSnapshotCapture)
}

// CommandCaptureConflict returns the first argument set beside capture that
// the capture cannot combine with, or "".
func CommandCaptureConflict(args map[string]any, capture string) string {
	if !CommandArgSet(args, capture) {
		return ""
	}
	for _, key := range captureExclusiveArgs {
		if key != capture && CommandArgSet(args, key) {
			return key
		}
	}
	return ""
}

// CommandArgSet reports an argument present with a non-empty value.
func CommandArgSet(args map[string]any, key string) bool {
	value, exists := args[key]
	return exists && value != nil && value != false && value != ""
}
