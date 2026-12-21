package migrations

import _ "embed"

//go:embed worker_stopping_and_bounds.sql
var workerStoppingAndBoundsSQL []byte

// WorkerStoppingAndBounds stores each worker's results_ahead bound and
// worker-level stop request timestamp on the workers row.
func WorkerStoppingAndBounds() Part { return sqlPart(workerStoppingAndBoundsSQL, 0) }
