package backup

import (
	"context"
	_ "embed"
	"fmt"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/checkpoint"
	"github.com/lycaon/lycaon/internal/session/store"
)

func validateRewindJournals(ctx context.Context, snapshot db.DBTX, files map[string]archiveSource) error {
	rows, err := snapshot.QueryContext(ctx, pendingRewindJournalsSQL)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var op store.RewindOperation
		if err := rows.Scan(&op.ID, &op.SessionID, &op.AnchorMessageID, &op.ProjectDir); err != nil {
			return err
		}
		rels, err := checkpoint.JournalRelPaths(op.ProjectDir, op.ID)
		if err != nil {
			return &InvalidError{Detail: err.Error()}
		}
		var (
			file archiveSource
			ok   bool
		)
		for _, rel := range rels {
			if candidate, found := files[filepath.ToSlash(rel)]; found && candidate.kind == fileKindRegular {
				file, ok = candidate, true
				break
			}
		}
		if !ok {
			return &InvalidError{Detail: "rewind journal is missing: " + op.ID}
		}
		journal, err := checkpoint.LoadJournal(file.path)
		if err == nil {
			err = journal.ValidateOperation(op)
		}
		if err != nil {
			return &InvalidError{Detail: fmt.Sprintf("rewind journal %s: %v", op.ID, err)}
		}
	}
	return rows.Err()
}

//go:embed pending_rewind_journals.sql
var pendingRewindJournalsSQL string
