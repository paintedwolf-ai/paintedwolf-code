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

type retarget struct {
	place    editorPlace
	from, at string
}

type editorPlace struct{ project, branch, root, path string }

type retargetedDocument struct {
	id       string
	from, to editorPlace
}

// settleEditorRetargets moves the documents of the renames that reached disk. A
// document follows every one that came after it was opened. One opened later
// belongs to another file and stays, and so does a document whose place is
// taken. Unfinished saves go with their document.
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
	var retargets []retarget
	for rows.Next() {
		var r retarget
		if err := rows.Scan(&r.place.project, &r.place.branch, &r.place.root, &r.from, &r.place.path, &r.at); err != nil {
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
	documents, err := retargetedDocuments(ctx, tx, retargets)
	if err != nil {
		return err
	}
	// Documents can change places, so all leave their paths before one arrives.
	for _, d := range documents {
		if _, err := tx.ExecContext(ctx, `UPDATE editor_documents SET path=id WHERE id=?`, d.id); err != nil {
			return fmt.Errorf("lift a renamed editor document: %w", err)
		}
	}
	for _, d := range documents {
		if _, err := tx.ExecContext(ctx, `UPDATE editor_documents SET path=?, revision=revision+1 WHERE id=?`, d.to.path, d.id); err != nil {
			return fmt.Errorf("settle a renamed editor document: %w", err)
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE editor_mutations SET path=(SELECT path FROM editor_documents WHERE id=document_id)
 WHERE status IN ('prepared','file_applied')`)
	return err
}

// retargetedDocuments returns the documents that the renames move, each to a
// place that is free once all of them have left theirs.
func retargetedDocuments(ctx context.Context, tx *sql.Tx, retargets []retarget) ([]retargetedDocument, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, project_id, branch_id, root_id, path, created_at FROM editor_documents ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var documents []retargetedDocument
	for rows.Next() {
		var d retargetedDocument
		var created string
		if err := rows.Scan(&d.id, &d.from.project, &d.from.branch, &d.from.root, &d.from.path, &created); err != nil {
			return nil, err
		}
		d.to = d.from
		for _, r := range retargets {
			folder := r.place
			folder.path = d.to.path
			below, inside := strings.CutPrefix(d.to.path+"/", r.from+"/")
			// Without its zone mark a shorter fraction sorts before a longer one.
			if folder == d.to && inside && strings.TrimRight(created, "Z") <= strings.TrimRight(r.at, "Z") {
				d.to.path = strings.TrimSuffix(r.place.path+"/"+below, "/")
			}
		}
		documents = append(documents, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for settled := false; !settled; {
		settled = true
		taken := make(map[editorPlace]bool, len(documents))
		for _, d := range documents {
			if d.to == d.from {
				taken[d.from] = true
			}
		}
		for i, d := range documents {
			if d.to == d.from {
				continue
			}
			if taken[d.to] {
				documents[i].to, settled = d.from, false
			}
			taken[d.to] = true
		}
	}
	var moving []retargetedDocument
	for _, d := range documents {
		if d.to != d.from {
			moving = append(moving, d)
		}
	}
	return moving, nil
}
