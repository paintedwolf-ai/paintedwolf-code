package history

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

// enrichmentBoundary classifies why a pending enrichment candidate may be
// promoted into the active rendered prefix.
type enrichmentBoundary string

const (
	enrichmentBoundaryColdOpen      enrichmentBoundary = "cold_open"
	enrichmentBoundaryNecessaryCut  enrichmentBoundary = "necessary_cut"
	enrichmentBoundaryDiscretionary enrichmentBoundary = "discretionary"
)

// enrichmentAdoptionState tracks whether the one allowed discretionary prefix
// adoption for the current episode without an intervening required break has
// already been spent.
type enrichmentAdoptionState struct {
	episodeID         string
	discretionaryUsed bool
}

// pendingEnrichment owns the staged-enrichment revision clock and each
// session's discretionary adoption budget. The compaction store remains the
// durable owner of staged candidates and is passed to each operation.
type pendingEnrichment struct {
	mu       sync.Mutex
	seq      atomic.Int64
	adoption scopedstore.LRU[enrichmentAdoptionState]
}

// compactionEpisodeID groups full reduction, chunks, and enrichment for one
// durable compaction episode on a source generation.
func compactionEpisodeID(sourceGen int, coveredOrd int64, coveredID string, sourceSeq int64) string {
	return fmt.Sprintf("ep:%d:%d:%s:%d", sourceGen, coveredOrd, coveredID, sourceSeq)
}

// nextRevision allocates a strictly monotonic chunk revision for a session,
// advancing past any valid durably staged revision left from an earlier run
// or process lifetime so unchanged-coverage enrichments remain ordered.
// Lookup errors are propagated rather than treated as absence.
func (p *pendingEnrichment) nextRevision(ctx context.Context, st Compaction, sessionID string) (int64, error) {
	rev := p.seq.Add(1)
	if st == nil || sessionID == "" {
		return rev, nil
	}
	existing, ok, err := st.GetPendingCompactionEnrichment(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	if ok && existing != nil && !existing.Corrupt && existing.ChunkRevision >= rev {
		for {
			cur := p.seq.Load()
			target := max(cur+1, existing.ChunkRevision+1)
			if p.seq.CompareAndSwap(cur, target) {
				return target, nil
			}
		}
	}
	return rev, nil
}

// prefixReplaced records that the rendered prefix is a new one. A cut, a repair
// and a cold open replace it anyway and take the staged record with them, so the
// next summary may again replace it once on its own.
func (p *pendingEnrichment) prefixReplaced(sessionID string) {
	if sessionID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.adoption.Delete(sessionID)
}

func (p *pendingEnrichment) claimDiscretionary(sessionID, episodeID string) bool {
	if sessionID == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st, ok := p.adoption.Load(sessionID)
	if ok && st.discretionaryUsed {
		return false
	}
	p.adoption.Store(sessionID, enrichmentAdoptionState{
		episodeID:         episodeID,
		discretionaryUsed: true,
	})
	return true
}

// stage durably stages completed valid enrichment and promotes it
// immediately when nothing rendered would be lost (no active prefix, or an
// active record without findings) or as the single discretionary adoption
// permitted for one valid episode without an intervening required break. Otherwise the staged candidate waits durably
// for the next eligible boundary (necessary cut, cold open, or restart rebuild).
func (p *pendingEnrichment) stage(ctx context.Context, st Compaction, immediate bool, info compaction.SessionInfo, snapshot store.CompactionView, view *store.CompactionView, chunkRevision int64) (bool, error) {
	episodeID := compactionEpisodeID(snapshot.Generation, snapshot.CoveredThroughOrd, snapshot.CoveredThroughID, snapshot.SourceSeq)
	candidate := store.PendingCompactionEnrichment{
		SourceGeneration:  snapshot.Generation,
		EpisodeID:         episodeID,
		ChunkRevision:     chunkRevision,
		CoveredThroughOrd: view.CoveredThroughOrd,
		CoveredThroughID:  view.CoveredThroughID,
		SourceSeq:         view.SourceSeq,
		Messages:          view.Messages,
		Continuation:      view.Continuation,
		TokensBefore:      view.TokensBefore,
		TokensAfter:       view.TokensAfter,
	}
	staged, err := st.StagePendingCompactionEnrichment(ctx, info.ID, candidate)
	if err != nil {
		return false, err
	}
	if !staged {
		return false, synthesisStale
	}
	// An immediate adoption does not spend the discretionary budget; an active
	// rendered prefix otherwise allows at most one discretionary adoption until the
	// next required break.
	if immediate || p.claimDiscretionary(info.ID, episodeID) {
		return st.PromotePendingCompactionEnrichment(ctx, info.ID, candidate)
	}
	return false, nil
}

// adopt validates and atomically promotes any staged enrichment when an
// eligible boundary is reached. Invalid or superseded candidates are
// discarded transactionally inside the store.
func (p *pendingEnrichment) adopt(ctx context.Context, st Compaction, sess *api.Session, boundary enrichmentBoundary) (*store.CompactionView, bool, error) {
	if st == nil || sess == nil {
		return nil, false, nil
	}
	if boundary == enrichmentBoundaryColdOpen || boundary == enrichmentBoundaryNecessaryCut {
		p.prefixReplaced(sess.ID)
	}
	pending, ok, err := st.GetPendingCompactionEnrichment(ctx, sess.ID)
	if err != nil || !ok || pending == nil {
		return nil, false, err
	}
	if boundary == enrichmentBoundaryDiscretionary && !p.claimDiscretionary(sess.ID, pending.EpisodeID) {
		return nil, false, nil
	}
	promoted, err := st.PromotePendingCompactionEnrichment(ctx, sess.ID, *pending)
	if err != nil || !promoted {
		return nil, false, err
	}
	view, hasView, err := st.GetCompactionView(ctx, sess.ID)
	if err != nil || !hasView || view == nil {
		return nil, false, err
	}
	sess.CompactionGeneration = view.Generation
	return view, true, nil
}
