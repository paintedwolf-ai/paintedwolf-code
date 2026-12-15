package editordoc

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/sourceledger"
)

type publicationSettlement struct {
	store  *Store
	ledger Ledger
}

func (c savePublisher) settlePublicationFailure(ctx context.Context, d *Document, m *Mutation, status MutationStatus, cause error) error {
	s := c.s
	changed, err := (publicationSettlement{store: s.store, ledger: s.ledger}).settle(ctx, d, m, status, cause)
	if err != nil {
		return err
	}
	if changed {
		s.changed(ctx, d, false)
	}
	return nil
}

// Terminal publication and retained agent bytes commit together.
func (s publicationSettlement) settle(ctx context.Context, d *Document, m *Mutation, status MutationStatus, cause error) (bool, error) {
	next, failed := *d, *m
	next.replicaCommit = nil
	failed.Status, failed.Error, failed.UpdatedAt = status, cause.Error(), time.Now().UTC()
	if status == MutationConflict {
		next.Diverged = true
	}
	var existing string
	err := s.store.db.QueryRowContext(ctx, `SELECT held_version_id FROM editor_agent_receipts WHERE document_id=? AND operation_id=?`, d.ID, m.ID).Scan(&existing)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	var prepared sourceledger.PreparedHeldEdit
	if err == nil && existing == "" {
		prepared, err = s.ledger.PrepareHeldEdit(ctx, sourceledger.HeldEdit{
			BranchID: d.BranchID, ProjectID: m.ProjectID, FileID: m.FileID, RootID: m.RootID, Path: m.Path,
			Content: m.AfterBytes, SHA256: m.AfterSHA256, Size: int64(len(m.AfterBytes)),
			SessionID: m.SessionID, Turn: m.Turn, ToolCallID: m.ToolCallID, ToolName: m.ToolName, TS: m.CreatedAt,
		})
		if err != nil {
			return false, err
		}
		defer prepared.Close()
	}
	err = s.store.Tx(ctx, func(tx *sql.Tx) error {
		var held string
		err := tx.QueryRowContext(ctx, `SELECT held_version_id FROM editor_agent_receipts WHERE document_id=? AND operation_id=?`, d.ID, m.ID).Scan(&held)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			if held == "" {
				if prepared == nil {
					return errors.New("agent receipt changed during publication settlement")
				}
				held, err = prepared.CommitTx(ctx, tx)
				if err != nil {
					return err
				}
			}
			next.HeldAgentVersionID = held
			publicationError := ""
			if status != MutationConflict {
				publicationError = cause.Error()
			}
			if _, err := tx.ExecContext(ctx, `UPDATE editor_agent_receipts SET held_version_id=?,publication_requested=0,publication_error=? WHERE document_id=? AND operation_id=?`, held, publicationError, d.ID, m.ID); err != nil {
				return err
			}
		}
		if next.Diverged != d.Diverged || next.HeldAgentVersionID != d.HeldAgentVersionID {
			next.Revision++
			next.UpdatedAt = failed.UpdatedAt
			if err := s.store.UpdateCASTx(ctx, tx, &next, d.Revision); err != nil {
				return err
			}
		}
		failed.Checkpoint = nil
		failed.BeforeCheckpoint = nil
		failed.Content, failed.BeforeBytes, failed.AfterBytes = "", nil, nil
		return s.store.UpdateMutationTx(ctx, tx, &failed)
	})
	if err != nil {
		return false, err
	}
	changed := next.Revision != d.Revision
	*d, *m = next, failed
	return changed, nil
}
