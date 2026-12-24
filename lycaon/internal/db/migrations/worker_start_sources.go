package migrations

import (
	"context"
	_ "embed"
)

//go:embed worker_start_sources.sql
var workerStartSourcesSQL []byte

// WorkerStartSources lets one tool call start several workers.
func WorkerStartSources() Part {
	part := sqlPart(workerStartSourcesSQL, 0)
	// The rebuilt index holds a few short keys of each job.
	part.Writes = func(_ context.Context, _ DBTX, storeBytes uint64) (uint64, error) { return storeBytes, nil }
	return part
}
