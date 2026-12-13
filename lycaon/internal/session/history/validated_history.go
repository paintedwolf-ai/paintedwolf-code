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

// CanonicalRowDigest hashes the authoritative model-visible fields of one
// canonical transcript row (ID, Ord, Role, Content, ToolCalls, ToolResult).
func CanonicalRowDigest(m api.Message) ([sha256.Size]byte, error) {
	raw, err := json.Marshal(struct {
		ID         string
		Ord        int64
		Role       api.MessageRole
		Content    string
		ToolCalls  []api.ToolCall
		ToolResult *api.ToolResult
		Artifacts  []string
	}{
		ID:         m.ID,
		Ord:        m.Ord,
		Role:       m.Role,
		Content:    m.Content,
		ToolCalls:  m.ToolCalls,
		ToolResult: m.ToolResult,
		Artifacts:  m.ArtifactIDs,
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
	if snap.BoundaryOrd == 0 && len(canonical) > 0 {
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

	// 2. Check compaction view generation continuity.
	curGen := 0
	if currentView != nil {
		curGen = currentView.Generation
	}
	if curGen != prior.Generation {
		return HistoryContinuityDecision{
			State:              HistoryContinuityGenerationChanged,
			ReprojectCanonical: true,
			AffectedOrdFrom:    1,
			AffectedOrdThrough: max(prior.LastRetainedOrd, prior.CoveredThroughOrd),
			Receipts: []modelcall.PromptChangeReceipt{{
				Kind:       modelcall.ReceiptSummaryPublished,
				Tier:       modelcall.PromptSourceTierHistory,
				OrdFrom:    1,
				OrdThrough: max(prior.LastRetainedOrd, prior.CoveredThroughOrd),
				Revision:   fmt.Sprintf("gen:%d", curGen),
				Reason:     "generation_changed",
			}},
		}, nil
	}

	// 3. Check covered watermark via CompactionViewCurrent (propagating storage errors).
	if prior.CoveredThroughOrd > 0 && compactionStore != nil {
		current, err := compactionStore.CompactionViewCurrent(ctx, sessionID, prior.CoveredThroughOrd, prior.CoveredThroughID, prior.SourceSeq)
		if err != nil {
			return HistoryContinuityDecision{}, err
		}
		if !current {
			// Distinguish lost boundary row vs mutated covered row.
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

	// 4. Index canonical rows by ordinal and verify boundary + EVERY retained suffix row.
	byOrd := make(map[int64]api.Message, len(canonical))
	for _, m := range canonical {
		if m.Ord <= 0 {
			continue
		}
		if _, dup := byOrd[m.Ord]; dup {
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
					Reason:     "duplicate_canonical_ordinal",
				}},
			}, nil
		}
		byOrd[m.Ord] = m
	}

	if prior.BoundaryOrd > 0 {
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

	// Verify EVERY retained suffix row (CompactionViewCurrent alone does not check these!).
	var minChanged, maxChanged int64
	for ord, wantDig := range prior.RetainedDigests {
		row, ok := byOrd[ord]
		if !ok {
			if minChanged == 0 || ord < minChanged {
				minChanged = ord
			}
			if ord > maxChanged {
				maxChanged = ord
			}
			continue
		}
		gotDig, err := CanonicalRowDigest(row)
		if err != nil {
			return HistoryContinuityDecision{}, err
		}
		if gotDig != wantDig {
			if minChanged == 0 || ord < minChanged {
				minChanged = ord
			}
			if ord > maxChanged {
				maxChanged = ord
			}
		}
	}
	if minChanged > 0 {
		return HistoryContinuityDecision{
			State:              HistoryContinuityRetainedSourceChanged,
			ReprojectCanonical: true,
			AffectedOrdFrom:    minChanged,
			AffectedOrdThrough: maxChanged,
			Receipts: []modelcall.PromptChangeReceipt{{
				Kind:       modelcall.ReceiptLineageChanged,
				Tier:       modelcall.PromptSourceTierHistory,
				OrdFrom:    minChanged,
				OrdThrough: maxChanged,
				Reason:     "retained_suffix_mutated",
			}},
		}, nil
	}

	// 5. Collect the validated uncovered suffix (ord > LastRetainedOrd) in order.
	var appended []api.Message
	for _, m := range canonical {
		if m.Ord > prior.LastRetainedOrd {
			appended = append(appended, m)
		}
	}
	return HistoryContinuityDecision{
		State:              HistoryContinuityPureAppend,
		ReprojectCanonical: false,
		AppendedRows:       appended,
	}, nil
}
