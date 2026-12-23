package app

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/session/execution"
)

// sessionFiles finds the folders stored sessions already have and finishes
// what an interrupted host left in them. It never creates a folder.
type sessionFiles struct {
	database *db.Store
	folders  *execution.Lifetime
}

func (b *serveBuilder) sessionFiles() sessionFiles {
	files := sessionFiles{}
	if b == nil {
		return files
	}
	files.database = b.storage.Database
	if b.sessions != nil && b.sessions.Manager != nil && b.sessions.Manager.Runner != nil {
		files.folders = b.sessions.Manager.Runner.Execution
	}
	return files
}

func (f sessionFiles) scratchExportDirectories(ctx context.Context, sessionID string) (scratchDir, metaDir string, exists bool, err error) {
	return f.folders.ExistingSessionScratchExportDirs(ctx, sessionID)
}

func (f sessionFiles) recoverLiveViews(ctx context.Context, views *outputviews.Manager) error {
	return f.eachSession(ctx, func(sessionID string) error {
		dir, exists, err := f.folders.ExistingSessionOutputDir(ctx, sessionID)
		if err != nil {
			return fmt.Errorf("live output views recovery for session %q: %w", sessionID, err)
		}
		if !exists || dir == "" {
			return nil
		}
		return views.RecoverInterruptedLiveViews(ctx, sessionID, dir)
	})
}

func (f sessionFiles) recoverScratchExports(ctx context.Context, exports *scratchexport.Service) error {
	return f.eachSession(ctx, func(sessionID string) error {
		scratchDir, metaDir, exists, err := f.scratchExportDirectories(ctx, sessionID)
		if err != nil {
			return fmt.Errorf("scratch export recovery for session %q: %w", sessionID, err)
		}
		if !exists || scratchDir == "" || metaDir == "" {
			return nil
		}
		if _, err := exports.Recover(ctx, metaDir, scratchDir, sessionID); err != nil {
			return fmt.Errorf("scratch export recovery for session %q: %w", sessionID, err)
		}
		return nil
	})
}

func (f sessionFiles) eachSession(ctx context.Context, visit func(sessionID string) error) error {
	sessionIDs, err := f.sessionIDs(ctx)
	if err != nil {
		return err
	}
	for _, sessionID := range sessionIDs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := visit(sessionID); err != nil {
			return err
		}
	}
	return nil
}

func (f sessionFiles) sessionIDs(ctx context.Context) ([]string, error) {
	if f.database == nil {
		return nil, nil
	}
	rows, err := f.database.QueryContext(ctx, `SELECT id FROM sessions`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var sessionIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		sessionIDs = append(sessionIDs, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return sessionIDs, nil
}
