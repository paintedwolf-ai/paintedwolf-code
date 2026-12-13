package history

import (
	"context"
	"fmt"
	"sync"

	"github.com/lycaon/lycaon/internal/llm/compaction"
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

var enrichmentAdoptionMu sync.Mutex

// compactionEpisodeID groups full reduction, chunks, and enrichment for one
// durable compaction episode on a source generation.
func compactionEpisodeID(sourceGen int, coveredOrd int64, coveredID string, sourceSeq int64) string {
	return fmt.Sprintf("ep:%d:%d:%s:%d", sourceGen, coveredOrd, coveredID, sourceSeq)
}

// nextEnrichmentRevision allocates a strictly monotonic chunk revision for a
// session, advancing past any valid durably staged revision left from an
// earlier run or process lifetime so unchanged-coverage enrichments remain
// ordered. Lookup errors are propagated rather than treated as absence.
func (m *Service) nextEnrichmentRevision(ctx context.Context, sessionID string) (int64, error) {
	rev := m.enrichmentSeq.Add(1)
	if m == nil || m.compactionStore == nil || sessionID == "" {
		return rev, nil
	}
	existing, ok, err := m.compactionStore.GetPendingCompactionEnrichment(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	if ok && existing != nil && !existing.Corrupt && existing.ChunkRevision >= rev {
		for {
			cur := m.enrichmentSeq.Load()
			target := max(cur+1, existing.ChunkRevision+1)
			if m.enrichmentSeq.CompareAndSwap(cur, target) {
				return target, nil
			}
		}
	}
	return rev, nil
}

func (m *Service) resetDiscretionaryAdoption(sessionID string) {
	if m == nil || sessionID == "" {
		return
	}
	enrichmentAdoptionMu.Lock()
	defer enrichmentAdoptionMu.Unlock()
	m.enrichmentAdoption.Delete(sessionID)
}

func (m *Service) claimDiscretionaryAdoption(sessionID, episodeID string) bool {
	if m == nil || sessionID == "" {
		return false
	}
	enrichmentAdoptionMu.Lock()
	defer enrichmentAdoptionMu.Unlock()
	st, ok := m.enrichmentAdoption.Load(sessionID)
	if ok && st.discretionaryUsed {
		return false
	}
	m.enrichmentAdoption.Store(sessionID, enrichmentAdoptionState{
		episodeID:         episodeID,
		discretionaryUsed: true,
	})
	return true
}

// stageAndMaybeAdoptEnrichment durably stages completed valid enrichment and
// promotes it immediately only on cold open (no active rendered prefix) or as
// the single discretionary adoption permitted for one valid episode without an
// intervening required break. Otherwise the staged candidate waits durably for
// the next eligible boundary (necessary cut, cold open, or restart rebuild).
func (m *Service) stageAndMaybeAdoptEnrichment(ctx context.Context, info compaction.SessionInfo, snapshot store.CompactionView, view *store.CompactionView, chunkRevision int64) error {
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
	staged, err := m.compactionStore.StagePendingCompactionEnrichment(ctx, info.ID, candidate)
	if err != nil {
		return err
	}
	if !staged {
		return synthesisStale
	}
	// Cold open (no active rendered prefix) adopts immediately without spending
	// the discretionary budget; an active rendered prefix allows at most one
	// discretionary adoption until the next required break.
	if !m.cutoffs.hasSession(info.ID) {
		_, err := m.compactionStore.PromotePendingCompactionEnrichment(ctx, info.ID, candidate)
		return err
	}
	if m.claimDiscretionaryAdoption(info.ID, episodeID) {
		_, err := m.compactionStore.PromotePendingCompactionEnrichment(ctx, info.ID, candidate)
		return err
	}
	return nil
}

// adoptPendingEnrichment validates and atomically promotes any staged
// enrichment when an eligible boundary is reached. Invalid or superseded
// candidates are discarded transactionally inside the store.
func (m *Service) adoptPendingEnrichment(ctx context.Context, sess *api.Session, boundary enrichmentBoundary) (*store.CompactionView, bool, error) {
	if m == nil || m.compactionStore == nil || sess == nil {
		return nil, false, nil
	}
	if boundary == enrichmentBoundaryColdOpen || boundary == enrichmentBoundaryNecessaryCut {
		m.resetDiscretionaryAdoption(sess.ID)
	}
	pending, ok, err := m.compactionStore.GetPendingCompactionEnrichment(ctx, sess.ID)
	if err != nil || !ok || pending == nil {
		return nil, false, err
	}
	if boundary == enrichmentBoundaryDiscretionary && !m.claimDiscretionaryAdoption(sess.ID, pending.EpisodeID) {
		return nil, false, nil
	}
	promoted, err := m.compactionStore.PromotePendingCompactionEnrichment(ctx, sess.ID, *pending)
	if err != nil || !promoted {
		return nil, false, err
	}
	view, hasView, err := m.compactionStore.GetCompactionView(ctx, sess.ID)
	if err != nil || !hasView || view == nil {
		return nil, false, err
	}
	sess.CompactionGeneration = view.Generation
	return view, true, nil
}
