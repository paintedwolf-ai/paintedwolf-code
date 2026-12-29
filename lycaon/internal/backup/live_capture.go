package backup

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/editoroutbox"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/howl/workspace"
)

// capturedWhileOpen reports a durable directory whose files a running engine
// keeps open. Its owner copies it; reading its files directly could tear them.
func capturedWhileOpen(dir string) bool {
	return dir == editoroutbox.Directory() || dir == enginepaths.SessionDatabaseDirName
}

// captureOpenDirectories precedes the database snapshot. Later outbox deliveries
// then remain replayable, and no investigation ledger is newer than its store.
func captureOpenDirectories(ctx context.Context, source, destination string, usage *RecoveryCaptureUsage) error {
	copied := func(path string) error { return usage.addFile(path, false) }
	release, err := editoroutbox.Acquire(ctx, source)
	if err != nil {
		return err
	}
	err = editoroutbox.Capture(ctx, source, destination, copied)
	release()
	if err != nil {
		return err
	}
	if err := workspace.CopySaved(ctx, filepath.Join(source, enginepaths.SessionDatabaseDirName), filepath.Join(destination, enginepaths.SessionDatabaseDirName), copied); err != nil {
		return fmt.Errorf("%w: %w", ErrCaptureIncomplete, err)
	}
	return nil
}
