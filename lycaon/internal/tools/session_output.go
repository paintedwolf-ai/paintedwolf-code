package tools

import (
	"context"
	"errors"
)

// SessionOutputUnavailableCode refuses output access without a host session folder.
const SessionOutputUnavailableCode = "SESSION_OUTPUT_UNAVAILABLE"

var ErrSessionOutputUnavailable = errors.New("session output is unavailable")

// CommandOutputReadUnavailableCode refuses a host read without verified retained bytes.
const CommandOutputReadUnavailableCode = "COMMAND_OUTPUT_READ_UNAVAILABLE"

// SessionOutputViewRepairer verifies and repairs read-only views under a
// session's @output directory at native-read and pre-launch boundaries.
type SessionOutputViewRepairer interface {
	VerifyAndRepairView(ctx context.Context, sessionID, outputDir, relPath string) error
	EnsureSessionViews(ctx context.Context, sessionID, outputDir string) error
}
