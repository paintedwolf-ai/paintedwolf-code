package runstate

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// ChatReader reads one chat.
type ChatReader interface {
	Get(ctx context.Context, sessionID string) (*api.Session, error)
}

// ChatWorkspace returns the folder a chat works in, empty when it has none. A
// chat that could not be read is an error, never an empty folder.
func ChatWorkspace(ctx context.Context, chats ChatReader, sessionID string) (string, error) {
	sessionID = strings.TrimSpace(sessionID)
	if chats == nil || sessionID == "" {
		return "", nil
	}
	chat, err := chats.Get(ctx, sessionID)
	if err != nil {
		return "", fmt.Errorf("read the project folder of chat %s: %w", sessionID, err)
	}
	if chat == nil {
		return "", nil
	}
	return strings.TrimSpace(chat.WorkspacePath), nil
}
