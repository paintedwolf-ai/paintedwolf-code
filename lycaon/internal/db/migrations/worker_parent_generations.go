package migrations

import _ "embed"

//go:embed worker_parent_generations.sql
var workerParentGenerationsSQL []byte

// WorkerParentGenerations adds sessions.worker_generation, a durable monotonic
// generation per parent session. It starts at 0, and triggers increment it in
// the same transaction as each relevant worker mutation.
func WorkerParentGenerations() Part { return sqlPart(workerParentGenerationsSQL, 0) }
