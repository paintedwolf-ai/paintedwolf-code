package history

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

// HistoryContinuityState classifies whether a prior projected history prefix
// can be held across an append-only step or must be canonically reprojected
// (Decision 002 / PC05).
type HistoryContinuityState string

const (
	HistoryContinuityPureAppend                HistoryContinuityState = "pure_append"
	HistoryContinuityCoveredSourceChanged      HistoryContinuityState = "covered_source_changed"
	HistoryContinuityRetainedSourceChanged     HistoryContinuityState = "retained_source_changed"
	HistoryContinuityLostBoundary              HistoryContinuityState = "lost_boundary"
	HistoryContinuityGenerationChanged         HistoryContinuityState = "generation_changed"
	HistoryContinuityRenderingAuthorityChanged HistoryContinuityState = "rendering_authority_changed"
	HistoryContinuityUnprovable                HistoryContinuityState = "unprovable"
)

// PriorHistorySnapshot captures the authoritative digests and metadata of a
// previously projected history prefix (never an old rendered prompt body).
type PriorHistorySnapshot struct {
	Generation         int
	CoveredThroughOrd  int64
	CoveredThroughID   string
	SourceSeq          int64
	TranscriptSeq      int64
	BoundaryOrd        int64
	BoundaryID         string
	LastRetainedOrd    int64
	RenderingAuthority string
	ValidatedAt        time.Time
	// RetainedDigests maps each retained canonical row's Ord (> CoveredThroughOrd
	// and <= LastRetainedOrd) to its canonical digest.
	RetainedDigests map[int64][sha256.Size]byte
}

// HistoryContinuityDecision reports the validated continuity outcome and the
// exact affected ordinal range / typed receipts when canonical reprojection is
// required.
type HistoryContinuityDecision struct {
	State              HistoryContinuityState
	ReprojectCanonical bool
	AffectedOrdFrom    int64
	AffectedOrdThrough int64
	AppendedRows       []api.Message
	Receipts           []modelcall.PromptChangeReceipt
}

// CanonicalRowDigest hashes all authoritative model-visible and rendering-relevant
// fields of one canonical transcript row.
func CanonicalRowDigest(m api.Message) ([sha256.Size]byte, error) {
	raw, err := json.Marshal(struct {
		ID                   string
		Ord                  int64
		Role                 api.MessageRole
		Content              string
		ContentParts         []api.MessageContentPart
		Authority            api.ContentAuthority
		Visibility           api.MessageVisibility
		ToolCalls            []api.ToolCall
		ToolResult           *api.ToolResult
		Artifacts            []string
		Reasoning            *api.ModelReasoning
		CompactionCheckpoint bool
		CompactedChunk       *api.CompactedChunkMeta
	}{
		ID:                   m.ID,
		Ord:                  m.Ord,
		Role:                 m.Role,
		Content:              m.Content,
		ContentParts:         m.ContentParts,
		Authority:            m.Authority,
		Visibility:           m.Visibility,
		ToolCalls:            m.ToolCalls,
		ToolResult:           m.ToolResult,
		Artifacts:            m.ArtifactIDs,
		Reasoning:            m.ModelReasoning,
		CompactionCheckpoint: m.CompactionCheckpoint,
		CompactedChunk:       m.CompactedChunk,
	})
	if err != nil {
		return [sha256.Size]byte{}, fmt.Errorf("canonical row digest ord=%d: %w", m.Ord, err)
	}
	return sha256.Sum256(raw), nil
}

// SnapshotFromCanonical builds a PriorHistorySnapshot from authoritative
// canonical rows and an optional compaction view.
func SnapshotFromCanonical(
	view *store.CompactionView,
	canonical []api.Message,
	renderingAuthority string,
	now time.Time,
) (PriorHistorySnapshot, error) {
	snap := PriorHistorySnapshot{
		RenderingAuthority: renderingAuthority,
		ValidatedAt:        now.UTC(),
		RetainedDigests:    make(map[int64][sha256.Size]byte, len(canonical)),
	}
	if view != nil {
		snap.Generation = view.Generation
		snap.CoveredThroughOrd = view.CoveredThroughOrd
		snap.CoveredThroughID = view.CoveredThroughID
		snap.SourceSeq = view.SourceSeq
		snap.TranscriptSeq = view.SourceSeq
	}
	for _, m := range canonical {
		if m.Seq > snap.TranscriptSeq {
			snap.TranscriptSeq = m.Seq
		}
		if m.Ord <= 0 {
			continue
		}
		if m.Ord == snap.CoveredThroughOrd {
			snap.BoundaryOrd = m.Ord
			snap.BoundaryID = m.ID
		}
		if m.Ord > snap.CoveredThroughOrd {
			dig, err := CanonicalRowDigest(m)
			if err != nil {
				return PriorHistorySnapshot{}, err
			}
			snap.RetainedDigests[m.Ord] = dig
			if m.Ord > snap.LastRetainedOrd {
				snap.LastRetainedOrd = m.Ord
			}
		}
	}
	if snap.CoveredThroughOrd == 0 && len(canonical) > 0 {
		for _, m := range canonical {
			if m.Ord > 0 {
				snap.BoundaryOrd = m.Ord
				snap.BoundaryID = m.ID
				break
			}
		}
	}
	return snap, nil
}

// SnapshotFromHistorySnapshot builds a PriorHistorySnapshot from one consistent
// store read-transaction snapshot. An invalidated view is never retained.
func SnapshotFromHistorySnapshot(
	hs store.HistorySnapshot,
	renderingAuthority string,
	now time.Time,
) (PriorHistorySnapshot, error) {
	var effectiveView *store.CompactionView
	if hs.View != nil && hs.ViewCurrent {
		effectiveView = hs.View
	}
	snap, err := SnapshotFromCanonical(effectiveView, hs.Canonical, renderingAuthority, now)
	if err != nil {
		return PriorHistorySnapshot{}, err
	}
	if hs.TranscriptSeq > 0 {
		snap.TranscriptSeq = hs.TranscriptSeq
	}
	if snap.CoveredThroughOrd > 0 && snap.BoundaryOrd == 0 && hs.BoundaryRow != nil && hs.BoundaryRow.Ord == snap.CoveredThroughOrd {
		snap.BoundaryOrd = hs.BoundaryRow.Ord
		snap.BoundaryID = hs.BoundaryRow.ID
	}
	return snap, nil
}

// ValidateHistoryContinuity evaluates Decision 002 using an explicit compaction
// repository check when coverage is present. Storage errors propagate directly.
func ValidateHistoryContinuity(
	ctx context.Context,
	compactionStore store.CompactionRepository,
	sessionID string,
	prior *PriorHistorySnapshot,
	currentView *store.CompactionView,
	canonical []api.Message,
	renderingAuthority string,
	now time.Time,
	maxValidationLag time.Duration,
) (HistoryContinuityDecision, error) {
	if dec, stop := checkContinuityBounds(prior, maxCanonicalSeq(currentView, canonical), now, maxValidationLag); stop {
		return dec, nil
	}
	if prior.RenderingAuthority != renderingAuthority {
		return renderingAuthorityChangedDecision(prior), nil
	}
	viewCurrent := currentView != nil
	if prior.CoveredThroughOrd > 0 {
		if compactionStore == nil {
			return unprovableDecision(1, prior.CoveredThroughOrd, "compaction_store_unavailable"), nil
		}
		cur, err := compactionStore.CompactionViewCurrent(ctx, sessionID, prior.CoveredThroughOrd, prior.CoveredThroughID, prior.SourceSeq)
		if err != nil {
			return HistoryContinuityDecision{}, err
		}
		viewCurrent = cur
	}
	snap := store.HistorySnapshot{
		TranscriptSeq: maxCanonicalSeq(currentView, canonical),
		View:          currentView,
		ViewCurrent:   viewCurrent,
		Canonical:     canonical,
	}
	return validateContinuitySnapshotCore(prior, snap)
}

// ValidateHistoryContinuityFromSnapshot evaluates Decision 002 against one
// consistent store read-transaction snapshot (no separate uncoordinated reads).
func ValidateHistoryContinuityFromSnapshot(
	prior *PriorHistorySnapshot,
	snap store.HistorySnapshot,
	renderingAuthority string,
	now time.Time,
	maxValidationLag time.Duration,
) (HistoryContinuityDecision, error) {
	if dec, stop := checkContinuityBounds(prior, snap.TranscriptSeq, now, maxValidationLag); stop {
		return dec, nil
	}
	if prior.RenderingAuthority != renderingAuthority {
		return renderingAuthorityChangedDecision(prior), nil
	}
	return validateContinuitySnapshotCore(prior, snap)
}

func checkContinuityBounds(
	prior *PriorHistorySnapshot,
	currentSeq int64,
	now time.Time,
	maxValidationLag time.Duration,
) (HistoryContinuityDecision, bool) {
	if prior == nil || (prior.LastRetainedOrd <= 0 && prior.CoveredThroughOrd <= 0) {
		return unprovableDecision(0, 0, "missing_prior_snapshot"), true
	}
	if currentSeq > 0 {
		if prior.TranscriptSeq > 0 {
			if currentSeq < prior.TranscriptSeq {
				return unprovableDecision(0, 0, "backwards_sequence_clock"), true
			}
			if currentSeq-prior.TranscriptSeq > messageview.MaxCompactionRevisionLag {
				return unprovableDecision(0, 0, "sequence_lag_exceeded"), true
			}
		}
		if prior.SourceSeq > 0 {
			if currentSeq < prior.SourceSeq {
				return unprovableDecision(0, 0, "backwards_sequence_clock"), true
			}
			if currentSeq-prior.SourceSeq > messageview.MaxCompactionRevisionLag {
				return unprovableDecision(0, 0, "sequence_lag_exceeded"), true
			}
		}
	}
	if !prior.ValidatedAt.IsZero() && !now.IsZero() {
		if now.Before(prior.ValidatedAt) {
			return unprovableDecision(0, 0, "backwards_clock"), true
		}
		if maxValidationLag > 0 && now.Sub(prior.ValidatedAt) > maxValidationLag {
			return unprovableDecision(0, 0, "validation_lag_exceeded"), true
		}
	}
	return HistoryContinuityDecision{}, false
}

func validateContinuitySnapshotCore(
	prior *PriorHistorySnapshot,
	snap store.HistorySnapshot,
) (HistoryContinuityDecision, error) {
	if dec, stop := checkCoveredContinuity(prior, snap); stop {
		return dec, nil
	}
	byOrd, dupDec := indexCanonicalOrdinals(snap.Canonical)
	if dupDec != nil {
		return *dupDec, nil
	}
	tailStart := boundedTailStart(snap)
	if dec, lost := checkBoundarySurvival(prior, byOrd, snap.BoundaryRow, snap.Truncated, tailStart); lost {
		return dec, nil
	}
	changedOrds, evictedOrds, err := detectRetainedMutations(prior, byOrd, snap.Truncated, tailStart)
	if err != nil {
		return HistoryContinuityDecision{}, err
	}
	evictedReceipts := buildDisjointReceiptsWithKind(evictedOrds, modelcall.ReceiptTailCutoffAdvanced, cutoffTailAdvanced)
	if len(changedOrds) > 0 {
		disjoint := buildDisjointOrdinalReceipts(changedOrds, "retained_suffix_mutated")
		receipts := append(evictedReceipts, disjoint...)
		return HistoryContinuityDecision{
			State:              HistoryContinuityRetainedSourceChanged,
			ReprojectCanonical: true,
			AffectedOrdFrom:    disjoint[0].OrdFrom,
			AffectedOrdThrough: disjoint[len(disjoint)-1].OrdThrough,
			Receipts:           receipts,
		}, nil
	}
	watermark := max(prior.LastRetainedOrd, prior.CoveredThroughOrd)
	var appended []api.Message
	for _, m := range snap.Canonical {
		if m.Ord > watermark {
			appended = append(appended, m)
		}
	}
	dec := HistoryContinuityDecision{
		State:              HistoryContinuityPureAppend,
		ReprojectCanonical: false,
		AppendedRows:       appended,
	}
	if len(evictedReceipts) > 0 {
		dec.AffectedOrdFrom = evictedReceipts[0].OrdFrom
		dec.AffectedOrdThrough = evictedReceipts[len(evictedReceipts)-1].OrdThrough
		dec.Receipts = evictedReceipts
	}
	return dec, nil
}

func checkCoveredContinuity(prior *PriorHistorySnapshot, snap store.HistorySnapshot) (HistoryContinuityDecision, bool) {
	if prior.CoveredThroughOrd > 0 {
		if snap.View == nil || !snap.ViewCurrent {
			return coveredInvalidationDecision(prior, snap.Canonical, snap.BoundaryRow), true
		}
		if snap.View.Generation != prior.Generation {
			coveredEnd := max(prior.CoveredThroughOrd, snap.View.CoveredThroughOrd)
			return generationChangedDecision(snap.View.Generation, coveredEnd), true
		}
		if snap.View.CoveredThroughOrd != prior.CoveredThroughOrd ||
			snap.View.CoveredThroughID != prior.CoveredThroughID ||
			snap.View.SourceSeq != prior.SourceSeq {
			coveredEnd := max(prior.CoveredThroughOrd, snap.View.CoveredThroughOrd)
			return HistoryContinuityDecision{
				State:              HistoryContinuityCoveredSourceChanged,
				ReprojectCanonical: true,
				AffectedOrdFrom:    1,
				AffectedOrdThrough: coveredEnd,
				Receipts: []modelcall.PromptChangeReceipt{{
					Kind:       modelcall.ReceiptLineageChanged,
					Tier:       modelcall.PromptSourceTierHistory,
					OrdFrom:    1,
					OrdThrough: coveredEnd,
					Reason:     "covered_watermark_changed",
				}},
			}, true
		}
		return HistoryContinuityDecision{}, false
	}
	if snap.View != nil && snap.ViewCurrent && snap.View.Generation != prior.Generation {
		return generationChangedDecision(snap.View.Generation, snap.View.CoveredThroughOrd), true
	}
	return HistoryContinuityDecision{}, false
}

func coveredInvalidationDecision(prior *PriorHistorySnapshot, canonical []api.Message, boundaryRow *api.Message) HistoryContinuityDecision {
	boundaryFound := boundaryRow != nil && boundaryRow.Ord == prior.CoveredThroughOrd && boundaryRow.ID == prior.CoveredThroughID
	if !boundaryFound {
		for _, m := range canonical {
			if m.Ord == prior.CoveredThroughOrd && m.ID == prior.CoveredThroughID {
				boundaryFound = true
				break
			}
		}
	}
	state := HistoryContinuityCoveredSourceChanged
	reason := "covered_source_changed"
	if !boundaryFound {
		state = HistoryContinuityLostBoundary
		reason = "lost_covered_boundary"
	}
	return HistoryContinuityDecision{
		State:              state,
		ReprojectCanonical: true,
		AffectedOrdFrom:    1,
		AffectedOrdThrough: prior.CoveredThroughOrd,
		Receipts: []modelcall.PromptChangeReceipt{{
			Kind:       modelcall.ReceiptLineageChanged,
			Tier:       modelcall.PromptSourceTierHistory,
			OrdFrom:    1,
			OrdThrough: prior.CoveredThroughOrd,
			Reason:     reason,
		}},
	}
}

func generationChangedDecision(gen int, coveredEnd int64) HistoryContinuityDecision {
	var receipts []modelcall.PromptChangeReceipt
	if coveredEnd > 0 {
		receipts = []modelcall.PromptChangeReceipt{{
			Kind:       modelcall.ReceiptSummaryPublished,
			Tier:       modelcall.PromptSourceTierHistory,
			OrdFrom:    1,
			OrdThrough: coveredEnd,
			Revision:   fmt.Sprintf("gen:%d", gen),
			Reason:     "generation_changed",
		}}
	}
	return HistoryContinuityDecision{
		State:              HistoryContinuityGenerationChanged,
		ReprojectCanonical: true,
		AffectedOrdFrom:    1,
		AffectedOrdThrough: coveredEnd,
		Receipts:           receipts,
	}
}

func renderingAuthorityChangedDecision(prior *PriorHistorySnapshot) HistoryContinuityDecision {
	through := max(prior.LastRetainedOrd, prior.CoveredThroughOrd)
	return HistoryContinuityDecision{
		State:              HistoryContinuityRenderingAuthorityChanged,
		ReprojectCanonical: true,
		AffectedOrdFrom:    1,
		AffectedOrdThrough: through,
		Receipts: []modelcall.PromptChangeReceipt{{
			Kind:       modelcall.ReceiptRecoveryChanged,
			Tier:       modelcall.PromptSourceTierHistory,
			OrdFrom:    1,
			OrdThrough: through,
			Reason:     "rendering_authority_changed",
		}},
	}
}

func unprovableDecision(from, through int64, reason string) HistoryContinuityDecision {
	return HistoryContinuityDecision{
		State:              HistoryContinuityUnprovable,
		ReprojectCanonical: true,
		AffectedOrdFrom:    from,
		AffectedOrdThrough: through,
		Receipts: []modelcall.PromptChangeReceipt{{
			Kind:       modelcall.ReceiptStateRebuilt,
			Tier:       modelcall.PromptSourceTierHistory,
			OrdFrom:    from,
			OrdThrough: through,
			Reason:     reason,
		}},
	}
}

func indexCanonicalOrdinals(canonical []api.Message) (map[int64]api.Message, *HistoryContinuityDecision) {
	byOrd := make(map[int64]api.Message, len(canonical))
	var prevOrd int64
	for _, m := range canonical {
		if m.Ord <= 0 {
			continue
		}
		if _, dup := byOrd[m.Ord]; dup || m.Ord <= prevOrd {
			reason := "duplicate_canonical_ordinal"
			if m.Ord < prevOrd {
				reason = "unordered_canonical_ordinal"
			}
			dec := unprovableDecision(m.Ord, m.Ord, reason)
			return nil, &dec
		}
		prevOrd = m.Ord
		byOrd[m.Ord] = m
	}
	return byOrd, nil
}

func boundedTailStart(snap store.HistorySnapshot) int64 {
	var first, second int64
	var firstID string
	for _, m := range snap.Canonical {
		if m.Ord <= 0 {
			continue
		}
		if first == 0 {
			first = m.Ord
			firstID = m.ID
			continue
		}
		second = m.Ord
		break
	}
	if snap.Truncated && first > 0 && second > first+1 &&
		snap.CurrentIntentRow != nil && snap.CurrentIntentRow.ID == firstID {
		return second
	}
	return first
}

func checkBoundarySurvival(prior *PriorHistorySnapshot, byOrd map[int64]api.Message, boundaryRow *api.Message, truncated bool, windowStart int64) (HistoryContinuityDecision, bool) {
	if prior.CoveredThroughOrd > 0 {
		row, ok := byOrd[prior.CoveredThroughOrd]
		if !ok && boundaryRow != nil && boundaryRow.Ord == prior.CoveredThroughOrd {
			row, ok = *boundaryRow, true
		}
		if !ok || row.ID != prior.CoveredThroughID {
			return HistoryContinuityDecision{
				State:              HistoryContinuityLostBoundary,
				ReprojectCanonical: true,
				AffectedOrdFrom:    prior.CoveredThroughOrd,
				AffectedOrdThrough: prior.CoveredThroughOrd,
				Receipts: []modelcall.PromptChangeReceipt{{
					Kind:       modelcall.ReceiptLineageChanged,
					Tier:       modelcall.PromptSourceTierHistory,
					OrdFrom:    prior.CoveredThroughOrd,
					OrdThrough: prior.CoveredThroughOrd,
					Reason:     "lost_covered_boundary",
				}},
			}, true
		}
		return HistoryContinuityDecision{}, false
	}
	if prior.BoundaryOrd > 0 {
		if truncated && windowStart > 0 && prior.BoundaryOrd < windowStart {
			// The prior boundary slid outside the bounded tail query due to
			// lawful tail pressure; do not misclassify it as a lost boundary.
			return HistoryContinuityDecision{}, false
		}
		row, ok := byOrd[prior.BoundaryOrd]
		if !ok || row.ID != prior.BoundaryID {
			return HistoryContinuityDecision{
				State:              HistoryContinuityLostBoundary,
				ReprojectCanonical: true,
				AffectedOrdFrom:    prior.BoundaryOrd,
				AffectedOrdThrough: prior.BoundaryOrd,
				Receipts: []modelcall.PromptChangeReceipt{{
					Kind:       modelcall.ReceiptLineageChanged,
					Tier:       modelcall.PromptSourceTierHistory,
					OrdFrom:    prior.BoundaryOrd,
					OrdThrough: prior.BoundaryOrd,
					Reason:     "lost_boundary_row",
				}},
			}, true
		}
	}
	return HistoryContinuityDecision{}, false
}

func detectRetainedMutations(prior *PriorHistorySnapshot, byOrd map[int64]api.Message, truncated bool, tailStart int64) (changedOrds []int64, evictedOrds []int64, err error) {
	for ord, wantDig := range prior.RetainedDigests {
		row, ok := byOrd[ord]
		if !ok {
			if truncated && tailStart > 0 && ord < tailStart {
				evictedOrds = append(evictedOrds, ord)
			} else {
				changedOrds = append(changedOrds, ord)
			}
			continue
		}
		gotDig, digErr := CanonicalRowDigest(row)
		if digErr != nil {
			return nil, nil, digErr
		}
		if gotDig != wantDig {
			changedOrds = append(changedOrds, ord)
		}
	}
	for ord := range byOrd {
		if ord > prior.CoveredThroughOrd && ord <= prior.LastRetainedOrd {
			if _, existed := prior.RetainedDigests[ord]; !existed {
				changedOrds = append(changedOrds, ord)
			}
		}
	}
	return changedOrds, evictedOrds, nil
}

func maxCanonicalSeq(view *store.CompactionView, canonical []api.Message) int64 {
	var seq int64
	if view != nil && view.SourceSeq > seq {
		seq = view.SourceSeq
	}
	for _, m := range canonical {
		if m.Seq > seq {
			seq = m.Seq
		}
	}
	return seq
}
