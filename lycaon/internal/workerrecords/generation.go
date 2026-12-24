package workerrecords

import (
	"context"
	"strings"
)

// ParentGeneration returns the durable monotonic worker-state generation for
// parentSessionID. Existing parents start at 0.
func (s *Store) ParentGeneration(ctx context.Context, parentSessionID string) (int64, error) {
	parentSessionID = strings.TrimSpace(parentSessionID)
	if s == nil || s.q == nil || parentSessionID == "" {
		return 0, nil
	}
	return s.q.GetWorkerParentGeneration(ctx, parentSessionID)
}
