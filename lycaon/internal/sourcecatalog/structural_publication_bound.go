package sourcecatalog

import (
	"context"

	"github.com/lycaon/lycaon/internal/pagedview"
)

// A proactive checkpoint can be delayed by other work. Compact an oversized
// candidate before attempting its compare-and-install, without blocking readers.
func (s *indexStore) prepareBoundedPublication(ctx context.Context, builder *structuralBuilder, expected int64) (*structuralGeneration, error) {
	candidate, err := builder.preparePublication(ctx, expected)
	if err != nil || len(candidate.segments) <= maxPublishedSegments {
		return candidate, err
	}
	defer candidate.close()
	work, err := newStructuralCompaction(ctx, s, candidate)
	if err != nil {
		return nil, err
	}
	defer work.close()
	packed, err := work.seal(ctx)
	if err != nil {
		return nil, err
	}
	if len(packed.segments) > maxPublishedSegments {
		packed.close()
		return nil, pagedview.ErrBudget
	}
	return packed, nil
}
