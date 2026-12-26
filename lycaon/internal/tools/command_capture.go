package tools

import (
	"context"

	"github.com/lycaon/lycaon/internal/confine"
)

// CaptureDirectory binds a one-shot command's streams to its launch directory.
type CaptureDirectory struct {
	Abs, Display string
	Files        []string
	Paths        confine.LaunchPaths
}

// Check verifies that the launch directory still refers to the reviewed folder.
func (d *CaptureDirectory) Check(ctx context.Context) error {
	file, err := d.Paths.OpenCwd(ctx)
	if err != nil {
		return err
	}
	return file.Close()
}

// CaptureInvocation identifies a command using one of the two retained capture modes.
func CaptureInvocation(args map[string]any) bool {
	_, terminal := args[CommandTerminalCapture]
	_, snapshot := args[CommandSnapshotCapture]
	return terminal || snapshot
}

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
