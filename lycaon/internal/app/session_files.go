package app

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/execution"
)

// sessionFiles finds the folders that stored sessions already have. It never
// creates one.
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

// eachOutputDirectory visits the output folder of every session that has one.
func (f sessionFiles) eachOutputDirectory(ctx context.Context, visit func(sessionID, dir string) error) error {
	return f.eachSession(ctx, func(sessionID string) error {
		dir, exists, err := f.folders.ExistingSessionOutputDir(ctx, sessionID)
		if err != nil {
			return fmt.Errorf("find output folder: %w", err)
		}
		if !exists || dir == "" {
			return nil
		}
		return visit(sessionID, dir)
	})
}

// eachScratchDirectory visits the scratch folder of every session that has one.
func (f sessionFiles) eachScratchDirectory(ctx context.Context, visit func(sessionID, scratchDir, metaDir string) error) error {
	return f.eachSession(ctx, func(sessionID string) error {
		scratchDir, metaDir, exists, err := f.scratchExportDirectories(ctx, sessionID)
		if err != nil {
			return fmt.Errorf("find scratch folder: %w", err)
		}
		if !exists || scratchDir == "" || metaDir == "" {
			return nil
		}
		return visit(sessionID, scratchDir, metaDir)
	})
}

func (f sessionFiles) eachSession(ctx context.Context, visit func(sessionID string) error) error {
	sessionIDs, err := f.sessionIDs(ctx)
	if err != nil {
		return err
	}
	return bootrecovery.Each(ctx, "session", sessionIDs, func(id string) string { return id },
		func(_ context.Context, sessionID string) error { return visit(sessionID) })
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
