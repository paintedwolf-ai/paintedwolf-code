package tools

import (
	"context"
	"errors"
)

var ErrSessionOutputUnavailable = errors.New("session output is unavailable")

// SessionOutputViews keeps the read-only files under a session's @output
// directory in step with their stored copies.
type SessionOutputViews interface {
	// VerifyAndRepairView makes one file readable, bringing it back if needed.
	VerifyAndRepairView(ctx context.Context, sessionID, outputDir, relPath string) error
	// EnsureSessionViews brings the output of the session's commands up to date.
	EnsureSessionViews(ctx context.Context, sessionID, outputDir string) error
	// HoldSessionFiles brings every file back and keeps all until release,
	// which the caller owns even when an error is returned.
	HoldSessionFiles(ctx context.Context, sessionID, outputDir string) (release func(), err error)
}
