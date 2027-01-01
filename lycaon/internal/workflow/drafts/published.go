package drafts

import (
	"context"
	"database/sql"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// Publication consumes only the draft whose bytes reached the project.
func (s *SQL) DeletePublished(ctx context.Context, draft Record) error {
	return s.queries.DeletePublishedWorkflowDraft(ctx, db.DeletePublishedWorkflowDraftParams{
		SessionID: draft.SessionID, WorkflowID: draft.WorkflowID, Version: draft.Version, ManifestYaml: draft.ManifestYAML, AuthoredYaml: draft.AuthoredYAML, CreatedAt: timelayout.Format(draft.CreatedAt),
	})
}

// DeletePublishedTx is DeletePublished in the caller's transaction.
func (s *SQL) DeletePublishedTx(ctx context.Context, tx *sql.Tx, draft Record) error {
	return (&SQL{queries: s.queries.WithTx(tx)}).DeletePublished(ctx, draft)
}

// UpsertTx is Upsert in the caller's transaction.
func (s *SQL) UpsertTx(ctx context.Context, tx *sql.Tx, sessionID string, manifestYAML []byte, createdBy Actor, composition *Composition) error {
	return (&SQL{queries: s.queries.WithTx(tx)}).Upsert(ctx, sessionID, manifestYAML, createdBy, composition)
}
