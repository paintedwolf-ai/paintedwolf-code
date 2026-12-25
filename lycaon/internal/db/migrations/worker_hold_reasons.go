package migrations

import _ "embed"

//go:embed worker_hold_reasons.sql
var workerHoldReasonsSQL []byte

// WorkerHoldReasons records what a held job waits for, and whether the pause of
// a run holds its workers.
func WorkerHoldReasons() Part { return sqlPart(workerHoldReasonsSQL, recoveryStorageWriteBytes) }
