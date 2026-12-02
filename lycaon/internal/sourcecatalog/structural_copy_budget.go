package sourcecatalog

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/scratch"
)

// Conservative replacement includes width growth of remapped ids, allocation
// tail pages of a rolling segment writer, and the SQLite remap B-tree.
func (g *structuralGeneration) initialCopyBudget() int64 {
	var encoded, records int64
	var extent *scratch.Extent
	for _, segment := range g.segments {
		b := segment.bytes
		b.mu.RLock()
		encoded += b.bytes
		records += b.records
		if b.spill != nil {
			extent = b.spill
		}
		b.mu.RUnlock()
	}
	g.copyPlan.Extent = extent
	if extent == nil {
		return 0
	}
	dest := encoded * 2
	g.copyPlan.Payload = dest + (1+dest/(structuralSegmentWriterTarget-maxStructuralSegmentEntry))*scratch.CatalogPageBytes
	return g.copyPlan.Payload + records*128 + 128<<10
}

// A sizing traversal writes only the bounded remap table. Maximum-width
// placeholder ids upper-bound the real copy. Each distinct source record is
// measured once, with the same rollover and page rounding as the destination.
type structuralCopySize struct{ current, allocated int64 }

func (s *structuralCopySize) writeRecord(ctx context.Context, body []byte) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	n := int64(len(body)) + structuralRecordHeaderSize
	if s.current+n > structuralSegmentWriterTarget {
		s.allocated += catalogPageRound(s.current)
		s.current = 0
	}
	s.current += n
	return math.MaxUint64, nil
}
func catalogPageRound(n int64) int64 {
	return (n + scratch.CatalogPageBytes - 1) / scratch.CatalogPageBytes * scratch.CatalogPageBytes
}

func measureStructuralCopy(ctx context.Context, g *structuralGeneration) (budget int64, err error) {
	w, err := newStructuralCheckpointWorkspace(ctx)
	if err != nil {
		return 0, err
	}
	defer func() {
		if closeErr := w.close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	size := new(structuralCopySize)
	copy := structuralGenerationCopy{writer: size, directoryPages: newStructuralDirectoryPages(nil, size), workspace: w}
	if _, err := copy.directory(ctx, g, g.directories.root, 0); err != nil {
		return 0, err
	}
	g.copyPlan.Payload = size.allocated + catalogPageRound(size.current)
	return g.copyPlan.Payload + w.budget.pages*w.budget.pageBytes, nil
}

// Most publications use the inexpensive bound. Only cost a traversal when
// that bound alone would prevent the replacement from fitting.
func (g *structuralGeneration) prepareCopyBudget(ctx context.Context, space *scratch.CatalogReservation) error {
	limit := defaultTreeStorePolicy().maxBytes
	g.copyBudget = g.initialCopyBudget()
	g.copyPlan.Total = g.copyBudget
	if space.FitsCopy(g.copyPlan, limit) {
		return nil
	}
	precise, err := measureStructuralCopy(ctx, g)
	if err != nil {
		return err
	}
	g.copyBudget = precise
	g.copyPlan.Total = precise
	if !space.FitsCopy(g.copyPlan, limit) {
		var source int64
		for _, seg := range g.segments {
			b := seg.bytes
			b.mu.RLock()
			if b.spill != nil {
				source += catalogPageRound(b.bytes)
			}
			b.mu.RUnlock()
		}
		descriptors.Process().NoteCatalogSpaceDenied()
		return &structuralPressure{source: source, replacement: precise, limit: limit, usage: scratch.CatalogWorkingSet()}
	}
	return nil
}

type structuralPressure struct {
	source, replacement, limit int64
	usage                      scratch.CatalogUsage
}

func (p *structuralPressure) intrinsic() bool { return p.source+p.replacement > p.limit }
func (p *structuralPressure) Error() string {
	reason := "awaiting released capacity"
	if p.intrinsic() {
		reason = "replacement exceeds working budget"
	}
	return fmt.Sprintf("source catalog %s (source=%d replacement=%d allocated=%d reserved=%d reusable=%d limit=%d)", reason, p.source, p.replacement, p.usage.Allocated, p.usage.Reserved, p.usage.Reusable, p.limit)
}
func (p *structuralPressure) Unwrap() error { return scratch.ErrCatalogCapacity }
