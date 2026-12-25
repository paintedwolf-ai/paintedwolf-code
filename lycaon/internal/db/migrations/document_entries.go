package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
)

//go:embed document_entries.go
var documentEntriesImplementation []byte

//go:embed document_entries.sql
var documentEntriesSQL []byte

var editorRetargetRetirement = Retirement{
	Table:   "editor_retargets",
	Discard: "a rename that a crash interrupted moves its documents before the drop",
}

// DocumentEntries records which file system entry an editor document was read
// from. The source ledger moves documents with their files, so the separate
// rename intents are settled and dropped.
func DocumentEntries() Part {
	return Part{
		Source: append(append([]byte{}, documentEntriesImplementation...), documentEntriesSQL...),
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			if err := settleEditorRetargets(ctx, tx); err != nil {
				return err
			}
			if err := DropReleased(ctx, tx, "source-manifests-and-command-records", editorRetargetRetirement); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, string(documentEntriesSQL))
			return err
		},
	}
}

// settleEditorRetargets moves the documents of each rename that reached disk.
// A document stays where another one already holds the new path, and so does one
// opened after the rename, which belongs to another file. Unfinished saves go
// with their document.
func settleEditorRetargets(ctx context.Context, tx *sql.Tx) error {
	// The first released plans name no branch; only the note says in which
	// worktree a rename ran. The host records an unfinished one there.
	if _, err := tx.ExecContext(ctx, `UPDATE source_mutations AS m SET plan_json=json_set(m.plan_json, '$.branch_id', r.branch_id)
 FROM editor_retargets r WHERE r.source_operation_id=m.id AND r.project_id=m.project_id AND r.branch_id<>'' AND m.status<>'committed'
 AND CASE WHEN json_valid(m.plan_json) THEN COALESCE(json_extract(m.plan_json, '$.branch_id'), '')='' END`); err != nil {
		return fmt.Errorf("name the branch of an unfinished rename: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT r.project_id, r.branch_id, r.root_id, r.from_path, r.to_path, r.created_at
 FROM editor_retargets r JOIN source_mutations m ON m.id=r.source_operation_id AND m.project_id=r.project_id
 WHERE m.status='committed' ORDER BY r.rowid`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	type retarget struct{ project, branch, root, from, to, at string }
	var retargets []retarget
	for rows.Next() {
		var r retarget
		if err := rows.Scan(&r.project, &r.branch, &r.root, &r.from, &r.to, &r.at); err != nil {
			return err
		}
		retargets = append(retargets, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, r := range retargets {
		if _, err := tx.ExecContext(ctx, `UPDATE editor_documents AS d
 SET path=?1 || substr(d.path, length(?2)+1), revision=d.revision+1
 WHERE d.project_id=?3 AND d.branch_id=?4 AND d.root_id=?5
 AND (d.path=?2 OR substr(d.path, 1, length(?2)+1)=?2 || '/')
 AND rtrim(d.created_at,'Z') <= rtrim(?6,'Z')
 AND NOT EXISTS (SELECT 1 FROM editor_documents o WHERE o.project_id=d.project_id AND o.branch_id=d.branch_id
  AND o.root_id=d.root_id AND o.path=?1 || substr(d.path, length(?2)+1))`,
			r.to, r.from, r.project, r.branch, r.root, r.at); err != nil {
			return fmt.Errorf("settle a renamed editor document: %w", err)
		}
	}
	if len(retargets) == 0 {
		return nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE editor_mutations SET path=(SELECT path FROM editor_documents WHERE id=document_id)
 WHERE status IN ('prepared','file_applied')`)
	return err
}
