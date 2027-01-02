package editordoc

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
)

// agentInputDigest identifies what an operation asked for. The revision that a
// review saw fences one attempt, so a retry after another review is the same
// operation.
func agentInputDigest(in AgentEdit) (string, error) {
	in.ReviewedRevision = 0
	encoded, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

// acceptedAgentEdit reports whether the document already holds this operation.
// The same operation ID with other input is a conflict.
func (s *Service) acceptedAgentEdit(ctx context.Context, d *Document, in AgentEdit) (bool, error) {
	var digest string
	err := s.store.db.QueryRowContext(ctx, `SELECT input_digest FROM editor_agent_receipts WHERE document_id=? AND operation_id=?`, d.ID, in.OperationID).Scan(&digest)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	want, err := agentInputDigest(in)
	if err != nil {
		return false, err
	}
	if digest != want {
		return false, ErrOperationConflict
	}
	return true, nil
}

func recordAgentReceipt(ctx context.Context, tx *sql.Tx, id string, in AgentEdit, held string, publish bool) error {
	digest, err := agentInputDigest(in)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO editor_agent_receipts
 (document_id,operation_id,input_digest,held_version_id,publication_requested)
 VALUES(?,?,?,?,?) ON CONFLICT(document_id,operation_id) DO UPDATE SET
 held_version_id=excluded.held_version_id,publication_requested=excluded.publication_requested`,
		id, in.OperationID, digest, held, publish)
	return err
}

// Retry admission precedes anchor resolution: an accepted edit may have removed
// its own anchors, and another replica may already have edited its result.
func (e agentEditPlanner) replayAgentEdit(ctx context.Context, d *Document, in AgentEdit) (*AgentEditResult, error) {
	s := e.s
	var digest, held, publicationError string
	var publish bool
	err := s.store.db.QueryRowContext(ctx, `SELECT input_digest,held_version_id,publication_requested,publication_error
 FROM editor_agent_receipts WHERE document_id=? AND operation_id=?`, d.ID, in.OperationID).Scan(&digest, &held, &publish, &publicationError)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	inputDigest, err := agentInputDigest(in)
	if err != nil {
		return nil, err
	}
	if digest != inputDigest {
		return nil, ErrOperationConflict
	}
	var origRev int64
	var committedSHA string
	saved := !publish && held == ""
	if publish {
		mutation, err := s.store.Mutation(ctx, in.OperationID)
		if err != nil {
			return nil, err
		}
		if mutation.Status == MutationPrepared || mutation.Status == MutationFileApplied {
			p, err := s.projectBranch(ctx, d.ProjectID, d.BranchID)
			if err != nil {
				return nil, err
			}
			if err := s.recoverMutation(ctx, p, mutation); err != nil {
				return nil, err
			}
			mutation, err = s.store.Mutation(ctx, in.OperationID)
			if err != nil {
				return nil, err
			}
		}
		saved = mutation.Status == MutationComplete
		origRev = mutation.DraftRevision
		if saved {
			committedSHA = mutation.AfterSHA256
		}
		if err := s.store.db.QueryRowContext(ctx, `SELECT held_version_id,publication_error FROM editor_agent_receipts WHERE document_id=? AND operation_id=?`, d.ID, in.OperationID).Scan(&held, &publicationError); err != nil {
			return nil, err
		}
	}
	current, err := s.store.Get(ctx, d.ID)
	if err != nil {
		return nil, err
	}
	if err := s.replicaProjection(ctx, current, nil); err != nil {
		return nil, err
	}
	if !publish {
		origRev, err = s.originalAgentOperationRevision(ctx, d.ID, in.OperationID)
		if err != nil {
			return nil, err
		}
		if saved && current.Revision == origRev {
			committedSHA = current.BaseSHA256
		}
	}
	result := &AgentEditResult{
		Document:          s.withParticipants(ctx, current),
		Saved:             saved,
		HeldVersionID:     held,
		Replayed:          true,
		CommittedRevision: origRev,
		CommittedSHA256:   committedSHA,
	}
	if publicationError != "" {
		result.PublicationError = errors.New(publicationError)
	}
	return result, nil
}

func (s *Service) originalAgentOperationRevision(ctx context.Context, documentID, operationID string) (int64, error) {
	queries := []string{
		`SELECT draft_revision FROM editor_mutations WHERE document_id=? AND id=?`,
		`SELECT revision FROM editor_replica_updates WHERE document_id=? AND operation_id=? ORDER BY revision DESC LIMIT 1`,
		`SELECT revision FROM source_text_contributions WHERE document_id=? AND operation_id=? ORDER BY revision DESC LIMIT 1`,
	}
	for _, q := range queries {
		var rev int64
		err := s.store.db.QueryRowContext(ctx, q, documentID, operationID).Scan(&rev)
		if err == nil && rev > 0 {
			return rev, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
	}
	return 0, nil
}
