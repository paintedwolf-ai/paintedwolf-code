package tools

import "github.com/lycaon/lycaon/internal/toolcontract"

// Command capture modes. A terminal capture runs the command alone in a
// host-owned session; a snapshot capture runs it like any other command.
const (
	CommandTerminalCapture = "terminal_capture"
	CommandSnapshotCapture = "snapshot_capture"
)

// captureExclusiveArgs are the captures, of which a call makes one.
var captureExclusiveArgs = []string{CommandTerminalCapture, CommandSnapshotCapture}

// CommandRunsAsWritten reports a call whose words reach the program without
// expansion: a terminal, or a command's terminal capture. A folder is reached
// there through cwd, not through a variable in the command.
func CommandRunsAsWritten(tool string, args map[string]any) bool {
	if !toolcontract.IsClass(tool, toolcontract.ClassCommandSurface) {
		return false
	}
	return !toolcontract.IsClass(tool, toolcontract.ClassProgramExecution) ||
		CommandArgSet(args, CommandTerminalCapture)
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
