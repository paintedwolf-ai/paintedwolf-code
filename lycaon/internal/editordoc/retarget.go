package editordoc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourcebranch"
)

type retargetRecord struct {
	ID, ProjectID, RootID, FromPath, ToPath, SourceOperationID string
	BranchID                                                   sourcebranch.ID
}

// UnsavedTextError refuses a rename onto a document with unsaved text. Its path
// has no file, so the file system alone would let the rename through.
type UnsavedTextError struct{ Path string }

func (e *UnsavedTextError) Error() string { return e.Path + " has unsaved text in the editor" }

// PrepareRetarget records that the documents at a path follow its rename.
func (l *LifecycleService) PrepareRetarget(ctx context.Context, p *project.Project, plan projectsource.SourceRenamePlan) (string, error) {
	s := l.s
	s.ops.Lock()
	defer s.ops.Unlock()
	if plan.OperationID == "" {
		return "", fmt.Errorf("source operation identity required")
	}
	now := time.Now().UTC()
	intent := &retargetRecord{
		ID: uuid.NewString(), SourceOperationID: plan.OperationID, ProjectID: p.ID, BranchID: p.BranchForRoot(plan.RootID), RootID: plan.RootID,
		FromPath: filepath.ToSlash(strings.TrimSpace(plan.From)),
		ToPath:   filepath.ToSlash(strings.TrimSpace(plan.To)),
	}
	if rootPath(p, plan.RootID) == "" {
		return "", ErrRootDetached
	}
	err := s.store.Tx(ctx, func(tx *sql.Tx) error {
		if err := requireNoUnsavedText(ctx, tx, intent); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO editor_retargets (id, project_id, branch_id, root_id, from_path, to_path, created_at, source_operation_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			intent.ID, intent.ProjectID, intent.BranchID, intent.RootID,
			intent.FromPath, intent.ToPath, now.Format(time.RFC3339Nano), intent.SourceOperationID)
		return err
	})
	if err != nil {
		return "", err
	}
	return intent.ID, nil
}

func (l *LifecycleService) ReconcileRetarget(ctx context.Context, id string) error {
	s := l.s
	s.ops.Lock()
	defer s.ops.Unlock()
	return s.reconcileRetargetLocked(ctx, id)
}

// ReconcilePendingRetargets resolves durable rename intents.
func (l *LifecycleService) ReconcilePendingRetargets(ctx context.Context) error {
	s := l.s
	s.ops.Lock()
	defer s.ops.Unlock()
	ids, err := s.pendingRetargets(ctx)
	if err != nil {
		return err
	}
	var reconcileErr error
	for _, id := range ids {
		if err := s.reconcileRetargetLocked(ctx, id); err != nil {
			reconcileErr = errors.Join(reconcileErr, err)
		}
	}
	return reconcileErr
}

func requireNoUnsavedText(ctx context.Context, tx *sql.Tx, intent *retargetRecord) error {
	var path string
	err := tx.QueryRowContext(ctx, `SELECT path FROM editor_documents WHERE project_id=? AND branch_id=? AND root_id=? AND dirty=1 AND (path=? OR substr(path, 1, length(?)+1)=?||'/') ORDER BY path LIMIT 1`,
		intent.ProjectID, intent.BranchID, intent.RootID, intent.ToPath, intent.ToPath, intent.ToPath).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return &UnsavedTextError{Path: path}
}

// reconcileRetargetLocked moves the documents of a finished rename and ends its
// intent in one transaction, so a rename is followed exactly once.
func (r externalReconciler) reconcileRetargetLocked(ctx context.Context, id string) error {
	s := r.s
	var moved, stayed []*Document
	var superseded []string
	err := s.store.Tx(ctx, func(tx *sql.Tx) error {
		intent, err := committedRetarget(ctx, tx, id)
		if err != nil || intent == nil {
			return err
		}
		if moved, stayed, superseded, err = s.retargetDocuments(ctx, tx, intent); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM editor_retargets WHERE id=?`, intent.ID)
		return err
	})
	if err != nil {
		return err
	}
	s.forgetDocuments(ctx, superseded)
	for _, document := range moved {
		if s.movedAt[document.ID] == nil {
			s.movedAt[document.ID] = make(map[int64]bool)
		}
		s.movedAt[document.ID][document.Revision] = true
	}
	for _, document := range append(moved, stayed...) {
		s.changed(ctx, document, false)
	}
	return nil
}

// committedRetarget reads the intent of a rename whose file has moved, or nil
// while the rename is unfinished and after its documents have followed.
func committedRetarget(ctx context.Context, tx *sql.Tx, id string) (*retargetRecord, error) {
	var intent retargetRecord
	err := tx.QueryRowContext(ctx, `SELECT r.id, r.project_id, r.branch_id, r.root_id, r.from_path, r.to_path, r.source_operation_id
 FROM editor_retargets r JOIN source_mutations m ON m.id=r.source_operation_id AND m.project_id=r.project_id
 WHERE r.id=? AND m.status=? AND json_extract(m.plan_json,'$.root_id')=r.root_id
   AND json_extract(m.plan_json,'$.from_path')=r.from_path AND json_extract(m.plan_json,'$.to_path')=r.to_path`,
		strings.TrimSpace(id), projectsource.SourceMutationCommitted).Scan(
		&intent.ID, &intent.ProjectID, &intent.BranchID, &intent.RootID,
		&intent.FromPath, &intent.ToPath, &intent.SourceOperationID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &intent, nil
}

// retargetDocuments takes the documents at or below a renamed path along, with
// their unfinished saves, and names the documents that gave way. A document that
// received unsaved text at the destination keeps its place; the arriving one
// then stayed at its old path, absent.
func (r externalReconciler) retargetDocuments(ctx context.Context, tx *sql.Tx, intent *retargetRecord) (moved, stayed []*Document, superseded []string, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM editor_documents WHERE project_id=? AND branch_id=? AND root_id=? AND (path=? OR substr(path, 1, length(?)+1)=?||'/') ORDER BY path`,
		intent.ProjectID, intent.BranchID, intent.RootID, intent.FromPath, intent.FromPath, intent.FromPath)
	if err != nil {
		return nil, nil, nil, err
	}
	ids, err := scanIDs(rows)
	if err != nil {
		return nil, nil, nil, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, id := range ids {
		occupant, unsaved, err := occupantAfterRename(ctx, tx, intent, id)
		if err != nil {
			return nil, nil, nil, err
		}
		if unsaved {
			_, err = tx.ExecContext(ctx, `UPDATE editor_documents SET absent=1, revision=revision+1, updated_at=? WHERE id=?`, now, id)
		} else {
			if occupant != "" {
				if err := deleteDocument(ctx, tx, occupant); err != nil {
					return nil, nil, nil, err
				}
				superseded = append(superseded, occupant)
			}
			_, err = tx.ExecContext(ctx, `UPDATE editor_documents SET path=?||substr(path, length(?)+1), revision=revision+1, updated_at=? WHERE id=?`, intent.ToPath, intent.FromPath, now, id)
			if err == nil {
				_, err = tx.ExecContext(ctx, `UPDATE editor_mutations SET path=(SELECT path FROM editor_documents WHERE id=document_id) WHERE document_id=? AND status IN (?,?)`, id, MutationPrepared, MutationFileApplied)
			}
		}
		if err != nil {
			return nil, nil, nil, err
		}
		document, err := r.s.store.scanDocument(ctx, tx.QueryRowContext(ctx, `SELECT `+documentColumns+` FROM editor_documents WHERE id=?`, id))
		// A foreign-vault document moves too, but has no readable draft to announce.
		if errors.Is(err, ErrRecoveryUnavailable) {
			continue
		}
		if err != nil {
			return nil, nil, nil, err
		}
		if unsaved {
			stayed = append(stayed, document)
		} else {
			moved = append(moved, document)
		}
	}
	return moved, stayed, superseded, nil
}

// occupantAfterRename finds the document at the path another one is moving to.
func occupantAfterRename(ctx context.Context, tx *sql.Tx, intent *retargetRecord, mover string) (id string, unsaved bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT there.id, there.dirty FROM editor_documents mover JOIN editor_documents there
 ON there.project_id=mover.project_id AND there.branch_id=mover.branch_id AND there.root_id=mover.root_id
 AND there.path=?||substr(mover.path, length(?)+1) AND there.id<>mover.id WHERE mover.id=?`,
		intent.ToPath, intent.FromPath, mover).Scan(&id, &unsaved)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return id, unsaved, err
}

func deleteDocument(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM source_text_contributions WHERE document_id=?`, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM editor_documents WHERE id=?`, id)
	return err
}

func scanIDs(rows *sql.Rows) ([]string, error) {
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// forgetDocuments drops the runtime state of documents whose rows are gone.
func (r externalReconciler) forgetDocuments(ctx context.Context, ids []string) {
	s := r.s
	if len(ids) == 0 {
		return
	}
	s.ForgetRemoved(ids)
	for _, id := range ids {
		delete(s.movedAt, id)
	}
	s.replicas.mu.Lock()
	for _, id := range ids {
		s.replicas.evict(ctx, id)
	}
	s.replicas.mu.Unlock()
	s.agentReads.mu.Lock()
	for key := range s.agentReads.bases {
		for _, id := range ids {
			if key.document == id {
				delete(s.agentReads.bases, key)
			}
		}
	}
	s.agentReads.mu.Unlock()
}

func (r externalReconciler) pendingRetargets(ctx context.Context) ([]string, error) {
	rows, err := r.s.store.db.QueryContext(ctx, `SELECT id FROM editor_retargets ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	return scanIDs(rows)
}
