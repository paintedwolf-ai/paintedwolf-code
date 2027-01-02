package requests

import (
	"context"
	"fmt"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/pkg/api"
)

// scanEnqueue writes host scan rows.
type scanEnqueue interface {
	Enqueue(ctx context.Context, req scanbase.EnqueueRequest) (*api.CodeScan, error)
}

// EnqueueMatchingScanners enqueues one row per overlapping registry scanner.
// Each row carries the engine's declared categories. An error comes with the
// scans enqueued before it.
func EnqueueMatchingScanners(ctx context.Context, coord scanEnqueue, candidates []scanbase.ScannerMeta, req scanbase.EnqueueRequest) ([]*api.CodeScan, error) {
	if coord == nil {
		return nil, fmt.Errorf("scan coordinator not configured")
	}
	out := make([]*api.CodeScan, 0, len(candidates))
	for _, meta := range candidates {
		sub := req
		sub.ScannerID = meta.ID
		sub.Categories = scanbase.NormalizeCategories(append([]api.ScanCategory(nil), meta.Categories...))
		rec, err := coord.Enqueue(ctx, sub)
		if err != nil {
			return out, fmt.Errorf("enqueue %s: %w", meta.ID, err)
		}
		out = append(out, rec)
	}
	return out, nil
}
