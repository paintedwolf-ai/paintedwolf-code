package modelcall

import (
	"crypto/sha256"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// PromptSourceTier classifies where a prompt source lives in the cache hierarchy.
type PromptSourceTier string

const (
	PromptSourceTierTools            PromptSourceTier = "tools"
	PromptSourceTierStanding         PromptSourceTier = "standing"
	PromptSourceTierHistory          PromptSourceTier = "history"
	PromptSourceTierTail             PromptSourceTier = "tail"
	PromptSourceTierProviderInserted PromptSourceTier = "provider_inserted"
)

// Standing prompt source identities emitted by host prompt assembly.
const (
	StandingSystemPromptSourceID    = "standing:system_prompt"
	StandingToolProceduresMessageID = "host-tool-procedures"
	StandingToolProceduresSourceID  = "standing:host-tool-procedures"
)

// StandingDecisionAuthority names the host decision or workflow authority that
// authorizes a standing-tier prompt change (ReceiptStandingDecision).
type StandingDecisionAuthority string

const (
	// StandingAuthorityRequestTools is an explicit successful request_tools
	// activation that expands standing tool procedures once for that request.
	StandingAuthorityRequestTools StandingDecisionAuthority = "request_tools"
	// StandingAuthorityTurnLoad is the host's own load of tools for a turn.
	StandingAuthorityTurnLoad StandingDecisionAuthority = "turn_load"
	// StandingAuthorityWorkflowSurface is a mandatory coordinator surface
	// transition declared by the workflow definition.
	StandingAuthorityWorkflowSurface StandingDecisionAuthority = "workflow_surface_transition"
	// StandingAuthorityToolOffer is a change of the tools the request offers
	// that the procedures speak of, decided outside a load of tools.
	StandingAuthorityToolOffer StandingDecisionAuthority = "tool_offer"
	// StandingAuthorityInputs is a change of the host facts a standing row
	// declares it was rendered from. RequestID names them.
	StandingAuthorityInputs StandingDecisionAuthority = "inputs_changed"
)

// PromptSourceEntry describes one logical prompt source assembled into a request.
// Only bounded digests, ranges, and typed facts are retained—never prompt text.
type PromptSourceEntry struct {
	SourceID      string
	Tier          PromptSourceTier
	RowKind       string
	OrdFrom       int64
	OrdThrough    int64
	Lineage       string
	Revision      string
	ContentDigest [sha256.Size]byte
	ByteLen       int
	// MessageIndex is the source's index in CompletionRequest.Messages, or -1
	// for tools and provider-inserted blocks.
	MessageIndex int
	// CacheBreakpoint records any explicit prompt-cache checkpoint placed on this
	// source so downstream rewrite bounds stop at the last written checkpoint.
	CacheBreakpoint api.PromptCacheTier
	// Inputs digests, by name, the host facts a standing row was rendered from.
	Inputs map[string]string
}

// PromptChangeReceiptKind names the typed transformation a receipt authorizes.
type PromptChangeReceiptKind string

const (
	ReceiptSummaryPublished   PromptChangeReceiptKind = "summary_published"
	ReceiptFitCutoffAdvanced  PromptChangeReceiptKind = "fit_cutoff_advanced"
	ReceiptWorkingSetAdvanced PromptChangeReceiptKind = "working_set_advanced"
	ReceiptTailCutoffAdvanced PromptChangeReceiptKind = "tail_cutoff_advanced"
	ReceiptToolBodyProjected  PromptChangeReceiptKind = "tool_body_projected"
	ReceiptOmissionInterval   PromptChangeReceiptKind = "omission_interval"
	ReceiptAnchorMoved        PromptChangeReceiptKind = "anchor_moved"
	ReceiptLineageChanged     PromptChangeReceiptKind = "lineage_changed"
	ReceiptConfigChanged      PromptChangeReceiptKind = "config_changed"
	ReceiptStateRebuilt       PromptChangeReceiptKind = "state_rebuilt"
	ReceiptStandingDecision   PromptChangeReceiptKind = "standing_decision"
	ReceiptToolSurfaceChange  PromptChangeReceiptKind = "tool_surface_change"
	ReceiptRecoveryChanged    PromptChangeReceiptKind = "recovery_changed"
	ReceiptControlChange      PromptChangeReceiptKind = "control_change"
)

// PromptChangeReceipt is a scoped authorization for a specific source identity
// or canonical ordinal interval and transformation kind. Mode labels alone
// never authorize content changes.
type PromptChangeReceipt struct {
	Kind       PromptChangeReceiptKind
	Tier       PromptSourceTier
	SourceID   string
	OrdFrom    int64
	OrdThrough int64
	Reason     string
	Revision   string
	RequestID  string
}

// IsValidReceiptKind reports whether k is a declared typed transformation kind.
func IsValidReceiptKind(k PromptChangeReceiptKind) bool {
	switch k {
	case ReceiptSummaryPublished,
		ReceiptFitCutoffAdvanced,
		ReceiptWorkingSetAdvanced,
		ReceiptTailCutoffAdvanced,
		ReceiptToolBodyProjected,
		ReceiptOmissionInterval,
		ReceiptAnchorMoved,
		ReceiptLineageChanged,
		ReceiptConfigChanged,
		ReceiptStateRebuilt,
		ReceiptStandingDecision,
		ReceiptToolSurfaceChange,
		ReceiptRecoveryChanged,
		ReceiptControlChange:
		return true
	default:
		return false
	}
}

// ReceiptKindAllowsReorder reports whether k authorizes changing the relative
// order of surviving sources (structural reprojection/rebuild rather than an
// in-place content edit).
func ReceiptKindAllowsReorder(k PromptChangeReceiptKind) bool {
	switch k {
	case ReceiptSummaryPublished,
		ReceiptAnchorMoved,
		ReceiptLineageChanged,
		ReceiptStateRebuilt,
		ReceiptConfigChanged:
		return true
	default:
		return false
	}
}

// ReceiptKindAllowsTier reports whether receipt kind k is applicable to
// content/structural changes in tier. For example, ReceiptControlChange applies
// only to cache-affecting controls/namespace, never to history or standing body edits.
func ReceiptKindAllowsTier(k PromptChangeReceiptKind, tier PromptSourceTier) bool {
	switch k {
	case ReceiptControlChange:
		return false
	case ReceiptToolSurfaceChange:
		return tier == PromptSourceTierTools
	case ReceiptStandingDecision:
		return tier == PromptSourceTierStanding
	case ReceiptSummaryPublished,
		ReceiptFitCutoffAdvanced,
		ReceiptWorkingSetAdvanced,
		ReceiptTailCutoffAdvanced,
		ReceiptToolBodyProjected,
		ReceiptOmissionInterval,
		ReceiptAnchorMoved,
		ReceiptLineageChanged,
		ReceiptStateRebuilt,
		ReceiptRecoveryChanged:
		return tier == PromptSourceTierHistory
	case ReceiptConfigChanged:
		return tier == PromptSourceTierTools || tier == PromptSourceTierStanding || tier == PromptSourceTierHistory
	default:
		return false
	}
}

// ReceiptKindAllowsRowKind reports whether receipt kind k is compatible with
// entry's RowKind (for example, ReceiptToolBodyProjected only authorizes tool
// rows, never plain user or assistant history rows).
func ReceiptKindAllowsRowKind(k PromptChangeReceiptKind, rowKind string) bool {
	if rowKind == "" {
		return true
	}
	switch k {
	case ReceiptToolBodyProjected:
		return rowKind == string(api.MessageRoleTool)
	default:
		return true
	}
}

// Covers reports whether this receipt authorizes a change to the entire entry.
// An unscoped receipt (empty SourceID and zero ordinal range) authorizes nothing.
// When Revision or an ordinal range is supplied alongside SourceID, both must match.
func (r PromptChangeReceipt) Covers(entry PromptSourceEntry) bool {
	if !IsValidReceiptKind(r.Kind) || !ReceiptKindAllowsTier(r.Kind, entry.Tier) || !ReceiptKindAllowsRowKind(r.Kind, entry.RowKind) || r.Tier != entry.Tier {
		return false
	}
	if r.Kind == ReceiptStandingDecision {
		switch StandingDecisionAuthority(r.Reason) {
		case StandingAuthorityInputs:
			if r.SourceID == "" || strings.TrimSpace(r.RequestID) == "" {
				return false
			}
		case StandingAuthorityRequestTools, StandingAuthorityTurnLoad, StandingAuthorityToolOffer:
			if entry.SourceID != StandingToolProceduresSourceID || strings.TrimSpace(r.RequestID) == "" {
				return false
			}
		case StandingAuthorityWorkflowSurface:
			if entry.SourceID != StandingSystemPromptSourceID && entry.SourceID != StandingToolProceduresSourceID {
				return false
			}
		default:
			return false
		}
	}
	if r.Revision != "" && entry.Revision != r.Revision {
		return false
	}
	if r.SourceID != "" {
		if r.SourceID != entry.SourceID {
			return false
		}
		if r.OrdFrom != 0 || r.OrdThrough != 0 {
			if r.OrdFrom <= 0 || r.OrdThrough < r.OrdFrom {
				return false
			}
			if entry.OrdFrom <= 0 || entry.OrdThrough < entry.OrdFrom {
				return false
			}
			return entry.OrdFrom >= r.OrdFrom && entry.OrdThrough <= r.OrdThrough
		}
		return true
	}
	if r.OrdFrom <= 0 || r.OrdThrough < r.OrdFrom {
		return false
	}
	if entry.OrdFrom <= 0 || entry.OrdThrough < entry.OrdFrom {
		return false
	}
	return entry.OrdFrom >= r.OrdFrom && entry.OrdThrough <= r.OrdThrough
}

// CoversRemoval reports whether this receipt authorizes removing prior during
// a transition targeting transitionRevision (for example, a gen:1 summary
// publication removing covered gen:0 rows). When transitionRevision is known
// and the receipt carries a Revision, it must strictly match transitionRevision
// (preventing a stale gen:0 receipt from authorizing a gen:1 removal).
func (r PromptChangeReceipt) CoversRemoval(prior PromptSourceEntry, transitionRevision string) bool {
	if r.Revision != "" && transitionRevision != "" {
		if r.Revision != transitionRevision {
			return false
		}
		adj := prior
		adj.Revision = transitionRevision
		return r.Covers(adj)
	}
	return r.Covers(prior)
}

// CoversReorder reports whether this receipt authorizes a relative-order move
// of entry (in addition to matching its identity, range, and revision).
func (r PromptChangeReceipt) CoversReorder(entry PromptSourceEntry) bool {
	return ReceiptKindAllowsReorder(r.Kind) && r.Covers(entry)
}

// PartiallyCovers reports whether this receipt overlaps an entry's ordinal
// interval without covering the entire entry.
func (r PromptChangeReceipt) PartiallyCovers(entry PromptSourceEntry) bool {
	if !IsValidReceiptKind(r.Kind) || r.Tier != entry.Tier {
		return false
	}
	if r.Revision != "" && entry.Revision != r.Revision {
		return false
	}
	if r.SourceID != "" && r.SourceID != entry.SourceID {
		return false
	}
	if r.OrdFrom <= 0 || r.OrdThrough < r.OrdFrom || entry.OrdFrom <= 0 || entry.OrdThrough < entry.OrdFrom {
		return false
	}
	if r.Covers(entry) {
		return false
	}
	return r.OrdFrom <= entry.OrdThrough && entry.OrdFrom <= r.OrdThrough
}

// PromptSourceSpan links a wire block back to one logical source (or sub-part).
type PromptSourceSpan struct {
	SourceID     string
	Tier         PromptSourceTier
	MessageIndex int
	OrdFrom      int64
	OrdThrough   int64
	// PartIndex and PartCount record 1:N splits of a single source across blocks.
	PartIndex int
	PartCount int
	// FragmentDigest hashes this specific source's projected wire fragment when
	// multiple sources are coalesced into a single wire block, so editing one
	// coalesced source does not alter an unchanged neighbor's digest.
	FragmentDigest [sha256.Size]byte
}

// WireBlockProvenance maps one final adapter wire block or element back to the
// assembly sources that contributed to it (1:1, 1:N split, N:1 merge, or
// provider-inserted).
type WireBlockProvenance struct {
	Section          ModelInputKind
	Role             string
	MessageIndex     int
	BlockIndex       int
	ProviderInserted bool
	Sources          []PromptSourceSpan
	ContentDigest    [sha256.Size]byte
	// ExpectedMergedDigest hashes the expected canonical serialized wire payload
	// of a multi-source merged block from its projected fragments, so unexplained
	// serialized drift is detected even when one constituent changed legally.
	ExpectedMergedDigest [sha256.Size]byte
	ByteLen              int
}

// HistoryOmissionInterval records one contiguous omitted ordinal range.
type HistoryOmissionInterval struct {
	From    int64 `json:"from"`
	Through int64 `json:"through"`
}

// PromptProvenance is the transient side-table attached to a CompletionRequest.
// It maps assembly identities and scoped change receipts through adapter
// projection to final wire blocks without entering the provider wire payload.
type PromptProvenance struct {
	ToolSelection ToolSelection
	Standing      StandingState
	History       HistoryCutState
	Sources       []PromptSourceEntry
	Receipts      []PromptChangeReceipt
	WireBlocks    []WireBlockProvenance
	Omissions     []HistoryOmissionInterval
	// CacheNamespace is an opaque tuple scoping provider cache residency
	// (endpoint/route, model, account/workspace, cache-affecting controls, affinity).
	CacheNamespace string
	// AttemptID uniquely identifies one dispatch attempt (separates retries and refreshes).
	AttemptID string
	// DispatchSeq orders foreground dispatches within a session/agent stream.
	DispatchSeq uint64
	// AgentID separates independent agent streams sharing a session or workspace.
	AgentID string
}

// Clone returns a shallow-independent copy of p suitable for request detachment.
func (p *PromptProvenance) Clone() *PromptProvenance {
	if p == nil {
		return nil
	}
	return &PromptProvenance{
		Sources:        slices.Clone(p.Sources),
		ToolSelection:  maps.Clone(p.ToolSelection),
		Standing:       p.Standing.Clone(),
		History:        p.History.Clone(),
		Receipts:       slices.Clone(p.Receipts),
		WireBlocks:     cloneWireBlocks(p.WireBlocks),
		Omissions:      slices.Clone(p.Omissions),
		CacheNamespace: p.CacheNamespace,
		AttemptID:      p.AttemptID,
		DispatchSeq:    p.DispatchSeq,
		AgentID:        p.AgentID,
	}
}

func cloneWireBlocks(src []WireBlockProvenance) []WireBlockProvenance {
	if len(src) == 0 {
		return nil
	}
	out := make([]WireBlockProvenance, len(src))
	for i, wb := range src {
		wb.Sources = slices.Clone(wb.Sources)
		out[i] = wb
	}
	return out
}

// SourceByMessageIndex returns the source entry associated with msgIdx, if any.
func (p *PromptProvenance) SourceByMessageIndex(msgIdx int) (PromptSourceEntry, bool) {
	if p == nil || msgIdx < 0 {
		return PromptSourceEntry{}, false
	}
	for _, src := range p.Sources {
		if src.MessageIndex == msgIdx {
			return src, true
		}
	}
	return PromptSourceEntry{}, false
}

// SpansForMessageIndices builds source spans for one or more original message
// indices (supporting N:1 merges/coalescing).
func (p *PromptProvenance) SpansForMessageIndices(indices ...int) []PromptSourceSpan {
	if len(indices) == 0 {
		return nil
	}
	spans := make([]PromptSourceSpan, 0, len(indices))
	for _, idx := range indices {
		if src, ok := p.SourceByMessageIndex(idx); ok {
			spans = append(spans, PromptSourceSpan{
				SourceID:     src.SourceID,
				Tier:         src.Tier,
				MessageIndex: idx,
				OrdFrom:      src.OrdFrom,
				OrdThrough:   src.OrdThrough,
			})
			continue
		}
		spans = append(spans, PromptSourceSpan{MessageIndex: idx})
	}
	return spans
}

// AddReceipts appends scoped change receipts to p, allocating p if needed.
func (p *PromptProvenance) AddReceipts(receipts ...PromptChangeReceipt) {
	if p == nil || len(receipts) == 0 {
		return
	}
	p.Receipts = append(p.Receipts, receipts...)
}
