package migrations

import (
	"context"
	_ "embed"
)

//go:embed worker_deliveries.sql
var workerDeliveriesSQL []byte

// WorkerDeliveries gives the accepted report of a worker job a row of its own.
func WorkerDeliveries() Part {
	part := sqlPart(workerDeliveriesSQL, 0)
	// The copied reports are part of the store already.
	part.Writes = func(_ context.Context, _ DBTX, storeBytes uint64) (uint64, error) { return storeBytes, nil }
	return part
}
