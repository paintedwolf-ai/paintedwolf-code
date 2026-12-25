package project

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
)

// UnsavedTextError refuses a removal that would lose text no file holds.
type UnsavedTextError struct {
	Documents []db.UnsavedEditorDocument
	busy      error
}

func (e *UnsavedTextError) Error() string {
	return fmt.Sprintf("%v: %d documents hold unsaved text", e.busy, len(e.Documents))
}

func (e *UnsavedTextError) Unwrap() error { return e.busy }

func refuseUnsavedText(ctx context.Context, database db.DBTX, projectID, rootID string, busy error) error {
	documents, err := db.UnsavedEditorDocuments(ctx, database, projectID, rootID)
	if err != nil {
		return err
	}
	if len(documents) > 0 {
		return &UnsavedTextError{Documents: documents, busy: busy}
	}
	return nil
}
