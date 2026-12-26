package inject

import (
	"context"

	"github.com/lycaon/lycaon/pkg/api"
)

// PathChanges names, for each path a refused call asked to change, the calls
// recorded as changing that file.
type PathChanges map[string]map[string]bool

// PathChangeReader looks up the recorded changes of a session's calls.
type PathChangeReader func(ctx context.Context, sess *api.Session, toolCallIDs, paths []string) (map[string]map[string]bool, error)

// ReadPathChanges looks up which calls after a refused change changed its file.
// A window without a refused path reads nothing.
func ReadPathChanges(ctx context.Context, read PathChangeReader, sess *api.Session, window []api.Message) (PathChanges, error) {
	if read == nil {
		return nil, nil
	}
	var calls, paths []string
	for _, message := range window[api.UserIntentBoundary(window):] {
		result := message.ToolResult
		if message.Role != api.MessageRoleTool || !pairedExecutionReceipt(result) {
			continue
		}
		if len(paths) > 0 {
			calls = append(calls, result.ToolCallID)
		}
		if path, _ := result.ToolArgs["path"].(string); path != "" && rejectedChange(result) {
			paths = append(paths, path)
		}
	}
	if len(calls) == 0 {
		return nil, nil
	}
	return read(ctx, sess, calls, paths)
}
