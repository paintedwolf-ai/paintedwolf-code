package sourceledger

import (
	"context"

	"github.com/lycaon/lycaon/internal/db"
)

// HasReviewedEffect binds a compacted mutation receipt to its committed actor
// and root. Missing provenance cannot prove either outcome.
func HasReviewedEffect(ctx context.Context, database db.DBTX, project, root, session, id string) bool {
	var found bool
	err := database.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM source_operations o JOIN source_effects e ON e.operation_id=o.id
 WHERE o.project_id=? AND o.session_id=? AND o.operation_key=? AND e.root_id=?
 )`, project, session, id, root).Scan(&found)
	return err == nil && found
}
