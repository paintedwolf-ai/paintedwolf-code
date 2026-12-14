package tools

// Command capture modes; each runs the command alone in a host-owned session.
const (
	CommandTerminalCapture = "terminal_capture"
	CommandSnapshotCapture = "snapshot_capture"
)

// captureExclusiveArgs are the command arguments a capture cannot combine
// with: each routes streams or lifetime the capture session owns.
var captureExclusiveArgs = []string{CommandTerminalCapture, CommandSnapshotCapture, "progress_update", "pipeline", "stdin", "stdin_from", "stdout_to", "stderr_to", "background"}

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
