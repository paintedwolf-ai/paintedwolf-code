package migrations

import _ "embed"

//go:embed process_runs.sql
var processRunsSQL []byte

// ProcessRuns adds the durable record of each command job. It starts empty:
// no earlier build recorded a job that was still running.
func ProcessRuns() Part { return sqlPart(processRunsSQL, recoveryStorageWriteBytes) }
