package tools

import (
	"context"
	"errors"
)

var ErrSessionOutputUnavailable = errors.New("session output is unavailable")

// SessionOutputViews keeps the read-only files under a session's @output
// directory in step with their stored copies.
type SessionOutputViews interface {
	// VerifyAndRepairView makes one file readable, writing it anew if needed.
	VerifyAndRepairView(ctx context.Context, sessionID, outputDir, relPath string) error
	// EnsureSessionViews brings the output of the session's commands up to date.
	EnsureSessionViews(ctx context.Context, sessionID, outputDir string) error
	// CountReleased counts the files under folders of @output that were removed
	// to make room for newer ones.
	CountReleased(ctx context.Context, sessionID string, folders []string) (int, error)
}
