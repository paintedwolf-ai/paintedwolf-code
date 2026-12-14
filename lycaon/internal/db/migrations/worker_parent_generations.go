package migrations

import _ "embed"

//go:embed worker_parent_generations.sql
var workerParentGenerationsSQL []byte

// WorkerParentGenerations adds a durable monotonic generation per parent
// session, initialized to 0 (absent row) for existing parents and upserted on
// first mutation in the same transaction as each relevant worker transition.
func WorkerParentGenerations() Part { return sqlPart(workerParentGenerationsSQL, 0) }
