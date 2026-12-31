package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"strings"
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
	if len(retargets) == 0 {
		return nil
	}

	type docKey struct{ project, branch, root, path string }
	type docRow struct {
		id, project, branch, root, origPath, curPath, createdAt string
		moved                                                   int
	}
	docRows, err := tx.QueryContext(ctx, `SELECT id, project_id, branch_id, root_id, path, created_at FROM editor_documents ORDER BY rowid`)
	if err != nil {
		return err
	}
	defer func() { _ = docRows.Close() }()
	var docs []docRow
	for docRows.Next() {
		var d docRow
		if err := docRows.Scan(&d.id, &d.project, &d.branch, &d.root, &d.origPath, &d.createdAt); err != nil {
			return err
		}
		d.curPath = d.origPath
		docs = append(docs, d)
	}
	if err := docRows.Err(); err != nil {
		return err
	}
	if err := docRows.Close(); err != nil {
		return err
	}

	// Advance each document across chained committed renames before checking
	// final occupancy, so a document opened later at an intermediate path does
	// not block an earlier document from reaching its final destination.
	for i := range docs {
		d := &docs[i]
		dCreated := strings.TrimRight(d.createdAt, "Z")
		for _, r := range retargets {
			if d.project != r.project || d.branch != r.branch || d.root != r.root {
				continue
			}
			if dCreated > strings.TrimRight(r.at, "Z") {
				continue
			}
			if d.curPath == r.from {
				d.curPath = r.to
				d.moved++
			} else if strings.HasPrefix(d.curPath, r.from+"/") {
				d.curPath = r.to + d.curPath[len(r.from):]
				d.moved++
			}
		}
	}

	occupied := make(map[docKey]int, len(docs))
	for _, d := range docs {
		occupied[docKey{d.project, d.branch, d.root, d.origPath}]++
	}
	for i := range docs {
		d := &docs[i]
		if d.moved == 0 || d.curPath == d.origPath {
			continue
		}
		dst := docKey{d.project, d.branch, d.root, d.curPath}
		if occupied[dst] > 0 {
			continue
		}
		src := docKey{d.project, d.branch, d.root, d.origPath}
		occupied[src]--
		occupied[dst]++
		if _, err := tx.ExecContext(ctx, `UPDATE editor_documents SET path=?, revision=revision+? WHERE id=?`, d.curPath, d.moved, d.id); err != nil {
			return fmt.Errorf("settle a renamed editor document: %w", err)
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE editor_mutations SET path=(SELECT path FROM editor_documents WHERE id=document_id)
 WHERE status IN ('prepared','file_applied')`)
	return err
}
