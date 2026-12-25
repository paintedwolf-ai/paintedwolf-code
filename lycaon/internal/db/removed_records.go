package db

import (
	"context"
	"encoding/json"
)

// RemovedKind names what a removal record is about.
type RemovedKind string

const (
	RemovedSession   RemovedKind = "session"
	RemovedWorkerJob RemovedKind = "worker_job"
	RemovedWorker    RemovedKind = "worker"
	RemovedScan      RemovedKind = "scan"
)

// RemovedRecords returns which of ids the store held once and removed. An id
// it has never held is absent, so its files stay.
func (q *Queries) RemovedRecords(ctx context.Context, kind RemovedKind, ids []string) (map[string]struct{}, error) {
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListRemovedRecords(ctx, ListRemovedRecordsParams{Kind: string(kind), IdsJson: string(raw)})
	if err != nil {
		return nil, err
	}
	removed := make(map[string]struct{}, len(rows))
	for _, id := range rows {
		removed[id] = struct{}{}
	}
	return removed, nil
}
