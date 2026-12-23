package migrations

import _ "embed"

//go:embed worker_assignment_state.sql
var workerAssignmentStateSQL []byte

// WorkerAssignmentState creates the worker_assignment_state view summarizing
// each worker's assignment readiness inputs once for all queue and notice
// readers.
func WorkerAssignmentState() Part { return sqlPart(workerAssignmentStateSQL, 0) }
