package tools

import (
	"context"
	"errors"
)

var ErrSessionOutputUnavailable = errors.New("session output is unavailable")

// SessionOutputViewRepairer verifies and repairs read-only views under a
// session's @output directory at native-read and pre-launch boundaries.
type SessionOutputViewRepairer interface {
	VerifyAndRepairView(ctx context.Context, sessionID, outputDir, relPath string) error
	EnsureSessionViews(ctx context.Context, sessionID, outputDir string) error
}
