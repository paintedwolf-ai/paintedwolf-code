package backup

import (
	"context"

	"github.com/lycaon/lycaon/internal/editoroutbox"
)

// Outbox capture precedes the database snapshot so later deliveries remain replayable.
// Only committed document records enter the snapshot.
func captureEditorOutbox(ctx context.Context, source, destination string, usage *RecoveryCaptureUsage) error {
	release, err := editoroutbox.Acquire(ctx, source)
	if err != nil {
		return err
	}
	defer release()
	return editoroutbox.Capture(ctx, source, destination, func(path string) error { return usage.addFile(path, false) })
}
