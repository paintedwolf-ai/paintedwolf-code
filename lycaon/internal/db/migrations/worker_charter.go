package migrations

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"fmt"
)

const workerCharterShape = "71791a3bfc3fa42b1304312ff8e283d40e40d386fbd0906c5c47f4aa933c7019"

var workerCharterStep = Step{
	ID:       "worker-charter",
	From:     Baseline{Revision: 5, Shape: sessionDeleteReclamationsShape},
	To:       Baseline{Revision: 5, Shape: workerCharterShape},
	Checksum: "3055a76c5ad08fe0d3ca23db2af6a7d0dd7a494e2f7040c1fb672c88c18e8a28",
}

//go:embed worker_charter.sql
var workerCharterSQL []byte

// WithWorkerCharter extends every registered format through session delete
// reclamations with the standing brief a worker's task charter renders,
// kept apart from its goal.
func (r *Registry) WithWorkerCharter(target Baseline) (*Registry, error) {
	previous := workerCharterStep.From
	sealed, err := r.WithSessionDeleteReclamations(previous)
	if err != nil {
		return nil, err
	}
	if target != workerCharterStep.To || fmt.Sprintf("%x", sha256.Sum256(workerCharterSQL)) != workerCharterStep.Checksum {
		return nil, fmt.Errorf("unrecognized worker charter storage format (got %s, want %s)", target.Shape, workerCharterStep.To.Shape)
	}
	sealed.formatSteps[previous] = composeStep(workerCharterStep, Part{
		Source: workerCharterSQL,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(workerCharterSQL))
			return err
		},
		// A constant-default column rewrites no rows.
		Writes: func(context.Context, DBTX, uint64) (uint64, error) { return recoveryStorageWriteBytes, nil },
	})
	sealed.current = target
	return sealed, nil
}
