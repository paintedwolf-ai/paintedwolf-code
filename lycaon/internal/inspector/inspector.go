// Package inspector defines evidence gates and persistence.
package inspector

import (
	"context"

	"github.com/lycaon/lycaon/internal/evidence"
)

// Inspector records evidence.
type Inspector interface {
	RecordEvidence(ctx context.Context, runID, slot string, rec evidence.Record) error
}
