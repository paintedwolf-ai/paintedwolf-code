package history

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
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
	BoundaryOrd        int64
	BoundaryID         string
	LastRetainedOrd    int64
	RenderingAuthority string
	ValidatedAt        time.Time
	// RetainedDigests maps each retained canonical row's Ord (> CoveredThroughOrd
	// and <= LastRetainedOrd) to its canonical (ID, content) digest.
	RetainedDigests map[int64][sha256.Size]byte
}

// HistoryContinuityDecision reports the validated continuity outcome and the
// exact affected ordinal range / typed receipt when canonical reprojection is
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
	}
	for _, m := range canonical {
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

// ValidateHistoryContinuity evaluates Decision 002 at one consistent snapshot:
//   - Propagates storage errors directly (never silently swallowing them).
//   - Rejects missing baseline, backwards clock, or lag exceeding maxValidationLag
//     without lengthening the store's validation horizon.
//   - Verifies generation, rendering authority, covered watermark via
//     CompactionViewCurrent, boundary survival, AND every retained suffix row
//     above the watermark.
//   - On pure append, returns the validated uncovered suffix (ord > LastRetainedOrd)
//     exactly once; on any invalidation, selects canonical reconstruction with
//     the exact affected ordinal range and typed receipt.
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
	if prior == nil || prior.LastRetainedOrd <= 0 && prior.CoveredThroughOrd <= 0 {
		return HistoryContinuityDecision{
			State:              HistoryContinuityUnprovable,
			ReprojectCanonical: true,
			Receipts: []modelcall.PromptChangeReceipt{{
				Kind:   modelcall.ReceiptStateRebuilt,
				Tier:   modelcall.PromptSourceTierHistory,
				Reason: "missing_prior_snapshot",
			}},
		}, nil
	}
	// Backwards clock or excessive validation lag -> unprovable; never lengthen horizon.
	if !prior.ValidatedAt.IsZero() && !now.IsZero() {
		if now.Before(prior.ValidatedAt) {
			return HistoryContinuityDecision{
				State:              HistoryContinuityUnprovable,
				ReprojectCanonical: true,
				Receipts: []modelcall.PromptChangeReceipt{{
					Kind:   modelcall.ReceiptStateRebuilt,
					Tier:   modelcall.PromptSourceTierHistory,
					Reason: "backwards_clock",
				}},
			}, nil
		}
		if maxValidationLag > 0 && now.Sub(prior.ValidatedAt) > maxValidationLag {
			return HistoryContinuityDecision{
				State:              HistoryContinuityUnprovable,
				ReprojectCanonical: true,
				Receipts: []modelcall.PromptChangeReceipt{{
					Kind:   modelcall.ReceiptStateRebuilt,
					Tier:   modelcall.PromptSourceTierHistory,
					Reason: "validation_lag_exceeded",
				}},
			}, nil
		}
	}

	// 1. Check rendering authority (recall availability, vision, projection capabilities).
	if prior.RenderingAuthority != renderingAuthority {
		return HistoryContinuityDecision{
			State:              HistoryContinuityRenderingAuthorityChanged,
			ReprojectCanonical: true,
			AffectedOrdFrom:    1,
			AffectedOrdThrough: max(prior.LastRetainedOrd, prior.CoveredThroughOrd),
			Receipts: []modelcall.PromptChangeReceipt{{
				Kind:       modelcall.ReceiptRecoveryChanged,
				Tier:       modelcall.PromptSourceTierHistory,
				OrdFrom:    1,
				OrdThrough: max(prior.LastRetainedOrd, prior.CoveredThroughOrd),
				Reason:     "rendering_authority_changed",
			}},
		}, nil
	}

	// 2. Check compaction view generation continuity (scoped strictly to covered range).
	curGen := 0
	var curCovered int64
	if currentView != nil {
		curGen = currentView.Generation
		curCovered = currentView.CoveredThroughOrd
	}
	if curGen != prior.Generation {
		coveredEnd := max(prior.CoveredThroughOrd, curCovered)
		return HistoryContinuityDecision{
			State:              HistoryContinuityGenerationChanged,
			ReprojectCanonical: true,
			AffectedOrdFrom:    1,
			AffectedOrdThrough: coveredEnd,
			Receipts: []modelcall.PromptChangeReceipt{{
				Kind:       modelcall.ReceiptSummaryPublished,
				Tier:       modelcall.PromptSourceTierHistory,
				OrdFrom:    1,
				OrdThrough: coveredEnd,
				Revision:   fmt.Sprintf("gen:%d", curGen),
				Reason:     "generation_changed",
			}},
		}, nil
	}

	// 3. Check covered watermark via CompactionViewCurrent (fail closed on nil store;
	// propagate storage errors directly).
	if prior.CoveredThroughOrd > 0 {
		if compactionStore == nil {
			return HistoryContinuityDecision{
				State:              HistoryContinuityUnprovable,
				ReprojectCanonical: true,
				AffectedOrdFrom:    1,
				AffectedOrdThrough: prior.CoveredThroughOrd,
				Receipts: []modelcall.PromptChangeReceipt{{
					Kind:       modelcall.ReceiptStateRebuilt,
					Tier:       modelcall.PromptSourceTierHistory,
					OrdFrom:    1,
					OrdThrough: prior.CoveredThroughOrd,
					Reason:     "compaction_store_unavailable",
				}},
			}, nil
		}
		current, err := compactionStore.CompactionViewCurrent(ctx, sessionID, prior.CoveredThroughOrd, prior.CoveredThroughID, prior.SourceSeq)
		if err != nil {
			return HistoryContinuityDecision{}, err
		}
		if !current {
			boundaryFound := false
			for _, m := range canonical {
				if m.Ord == prior.CoveredThroughOrd && m.ID == prior.CoveredThroughID {
					boundaryFound = true
					break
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
			}, nil
		}
	}

	// 4. Index canonical rows by ordinal, rejecting duplicates and non-monotonic
	// ordering, and verify boundary + EVERY retained suffix row + no unexplained
	// insertions within the held range.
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
			return HistoryContinuityDecision{
				State:              HistoryContinuityUnprovable,
				ReprojectCanonical: true,
				AffectedOrdFrom:    m.Ord,
				AffectedOrdThrough: m.Ord,
				Receipts: []modelcall.PromptChangeReceipt{{
					Kind:       modelcall.ReceiptStateRebuilt,
					Tier:       modelcall.PromptSourceTierHistory,
					OrdFrom:    m.Ord,
					OrdThrough: m.Ord,
					Reason:     reason,
				}},
			}, nil
		}
		prevOrd = m.Ord
		byOrd[m.Ord] = m
	}

	if prior.CoveredThroughOrd > 0 {
		row, ok := byOrd[prior.CoveredThroughOrd]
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
			}, nil
		}
	} else if prior.BoundaryOrd > 0 {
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
			}, nil
		}
	}

	// Verify EVERY retained suffix row AND reject unexplained insertions within
	// the held range (prior.CoveredThroughOrd < ord <= prior.LastRetainedOrd).
	var changedOrds []int64
	for ord, wantDig := range prior.RetainedDigests {
		row, ok := byOrd[ord]
		if !ok {
			changedOrds = append(changedOrds, ord)
			continue
		}
		gotDig, err := CanonicalRowDigest(row)
		if err != nil {
			return HistoryContinuityDecision{}, err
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
	if len(changedOrds) > 0 {
		// Emit minimal disjoint receipts for each contiguous changed interval so
		// edits at ordinals 3 and 8 never create a blanket [3..8] waiver over 4..7.
		disjoint := buildDisjointOrdinalReceipts(changedOrds, "retained_suffix_mutated")
		return HistoryContinuityDecision{
			State:              HistoryContinuityRetainedSourceChanged,
			ReprojectCanonical: true,
			AffectedOrdFrom:    disjoint[0].OrdFrom,
			AffectedOrdThrough: disjoint[len(disjoint)-1].OrdThrough,
			Receipts:           disjoint,
		}, nil
	}

	// 5. Collect the validated uncovered suffix strictly above the held watermark
	// max(LastRetainedOrd, CoveredThroughOrd) so a fully covered transcript
	// followed by one append returns ONLY that new row.
	watermark := max(prior.LastRetainedOrd, prior.CoveredThroughOrd)
	var appended []api.Message
	for _, m := range canonical {
		if m.Ord > watermark {
			appended = append(appended, m)
		}
	}
	return HistoryContinuityDecision{
		State:              HistoryContinuityPureAppend,
		ReprojectCanonical: false,
		AppendedRows:       appended,
	}, nil
}

func buildDisjointOrdinalReceipts(ords []int64, reason string) []modelcall.PromptChangeReceipt {
	// Sort ascending and deduplicate.
	for i := 1; i < len(ords); i++ {
		for j := i; j > 0 && ords[j] < ords[j-1]; j-- {
			ords[j], ords[j-1] = ords[j-1], ords[j]
		}
	}
	var out []modelcall.PromptChangeReceipt
	start, end := ords[0], ords[0]
	for _, ord := range ords[1:] {
		if ord == end {
			continue
		}
		if ord == end+1 {
			end = ord
			continue
		}
		out = append(out, modelcall.PromptChangeReceipt{
			Kind:       modelcall.ReceiptLineageChanged,
			Tier:       modelcall.PromptSourceTierHistory,
			OrdFrom:    start,
			OrdThrough: end,
			Reason:     reason,
		})
		start, end = ord, ord
	}
	out = append(out, modelcall.PromptChangeReceipt{
		Kind:       modelcall.ReceiptLineageChanged,
		Tier:       modelcall.PromptSourceTierHistory,
		OrdFrom:    start,
		OrdThrough: end,
		Reason:     reason,
	})
	return out
}
