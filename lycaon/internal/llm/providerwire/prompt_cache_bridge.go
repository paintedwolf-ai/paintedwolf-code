package providerwire

import (
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/pkg/api"
)

// BridgeConstraint names why a prior-boundary bridge checkpoint was or was not
// emitted (Decision 001 / PC07).
type BridgeConstraint string

const (
	BridgeNone               BridgeConstraint = ""
	BridgeApplied            BridgeConstraint = "bridge_applied"
	BridgeWithinLookback     BridgeConstraint = "within_lookback"
	BridgePriorNotSurviving  BridgeConstraint = "prior_not_surviving"
	BridgeCoincidentBoundary BridgeConstraint = "coincident_boundary"
	BridgeSlotLimit          BridgeConstraint = "slot_limit"
	BridgeIneligiblePosition BridgeConstraint = "ineligible_position"
	BridgeBelowMinPrefix     BridgeConstraint = "below_min_prefix"
)

// PriorBoundaryRecord holds the last successful eligible history boundary
// identity and projected prefix digest for one scoped agent/route/namespace.
type PriorBoundaryRecord struct {
	BoundaryID   string
	PrefixDigest [sha256.Size]byte
}

type priorBoundaryStore struct {
	mu      sync.Mutex
	records map[string]PriorBoundaryRecord
}

var globalPriorBoundaryStore = &priorBoundaryStore{
	records: make(map[string]PriorBoundaryRecord),
}

func priorBoundaryScopeKey(req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy) string {
	sess := strings.TrimSpace(req.Debug.SessionID)
	if sess == "" {
		return ""
	}
	raw, _ := json.Marshal([5]string{
		sess,
		strings.TrimSpace(req.Debug.AgentType),
		strings.TrimSpace(policy.Profile),
		strings.TrimSpace(req.Model),
		strings.TrimSpace(req.Debug.Purpose),
	})
	return string(raw)
}

// RecordCommittedHistoryBoundary records the last successful eligible history
// boundary (its durable ID and prefix digest through that boundary) for the
// scoped (session, agent, route/profile, model, purpose) so the next warm
// append can place a bridge checkpoint when the prior boundary leaves lookback.
func RecordCommittedHistoryBoundary(req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy) {
	key := priorBoundaryScopeKey(req, policy)
	if key == "" {
		return
	}
	histIdx := -1
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].PromptCacheBreakpoint == api.PromptCacheTierHistory {
			histIdx = i
			break
		}
	}
	if histIdx < 0 || req.Messages[histIdx].ID == "" {
		return
	}
	rec := PriorBoundaryRecord{
		BoundaryID:   req.Messages[histIdx].ID,
		PrefixDigest: projectedPrefixDigest(req.Messages[:histIdx+1]),
	}
	globalPriorBoundaryStore.mu.Lock()
	globalPriorBoundaryStore.records[key] = rec
	globalPriorBoundaryStore.mu.Unlock()
}

// ClearCommittedHistoryBoundaries resets process-local prior boundary state (used in tests).
func ClearCommittedHistoryBoundaries() {
	globalPriorBoundaryStore.mu.Lock()
	clear(globalPriorBoundaryStore.records)
	globalPriorBoundaryStore.mu.Unlock()
}

func (s *priorBoundaryStore) lookup(key string) (PriorBoundaryRecord, bool) {
	if key == "" {
		return PriorBoundaryRecord{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[key]
	return rec, ok
}

func projectedPrefixDigest(prefix []api.Message) [sha256.Size]byte {
	type row struct {
		ID      string
		Role    api.MessageRole
		Content string
	}
	rows := make([]row, len(prefix))
	for i, m := range prefix {
		rows[i] = row{ID: m.ID, Role: m.Role, Content: m.Content}
	}
	raw, _ := json.Marshal(rows)
	return sha256.Sum256(raw)
}

// BridgePlanInput captures the resolved profile rules and prior surviving
// history boundary needed to decide whether a bridge checkpoint is required.
type BridgePlanInput struct {
	Messages             []api.Message
	BaseBreakpoints      []PromptCacheBreakpoint
	MaxSlots             int
	LookbackLimit        int // 20 for Direct/Bedrock Claude (0..19 hit, >=20 needs bridge); 0 for exact-only (Nova)
	CollapseLikeToolRuns bool
	PriorBoundaryID      string
	PriorPrefixDigest    [sha256.Size]byte
	// PriorBoundaryIndex is optional when PriorBoundaryID is empty; must be >= 0
	// only when HasPriorBoundaryIndex is true so zero-value never fabricates index 0.
	HasPriorBoundaryIndex bool
	PriorBoundaryIndex    int
	HistoryLifetime       time.Duration
	MinPrefixTokens       int
	PriorPrefixTokens     int
}

// BridgePlanResult returns the final deduplicated, slot-bounded breakpoints
// in ascending message order along with the typed bridge decision/constraint.
type BridgePlanResult struct {
	Breakpoints    []PromptCacheBreakpoint
	BridgeIndex    int
	Distance       int
	Constraint     BridgeConstraint
	UsedBridgeSlot bool
}

func dedupeBreakpoints(bps []PromptCacheBreakpoint) []PromptCacheBreakpoint {
	if len(bps) <= 1 {
		return bps
	}
	byIdx := make(map[int]PromptCacheBreakpoint, len(bps))
	order := make([]int, 0, len(bps))
	for _, bp := range bps {
		if existing, dup := byIdx[bp.Index]; dup {
			if bp.Tier == api.PromptCacheTierStanding || bp.Lifetime > existing.Lifetime {
				byIdx[bp.Index] = bp
			}
			continue
		}
		byIdx[bp.Index] = bp
		order = append(order, bp.Index)
	}
	slices.Sort(order)
	out := make([]PromptCacheBreakpoint, 0, len(order))
	for _, idx := range order {
		out = append(out, byIdx[idx])
	}
	return out
}

// prioritizeStandingAndHistory preserves standing and current history checkpoints
// over any extra intermediate slots when bounding to maxSlots.
func prioritizeStandingAndHistory(bps []PromptCacheBreakpoint, maxSlots int) []PromptCacheBreakpoint {
	if len(bps) <= maxSlots {
		return bps
	}
	if maxSlots <= 0 {
		return nil
	}
	var standing, currentHistory *PromptCacheBreakpoint
	for i := range bps {
		if bps[i].Tier == api.PromptCacheTierStanding {
			bp := bps[i]
			standing = &bp
		} else if bps[i].Tier == api.PromptCacheTierHistory {
			bp := bps[i]
			currentHistory = &bp
		}
	}
	var kept []PromptCacheBreakpoint
	if standing != nil && len(kept) < maxSlots {
		kept = append(kept, *standing)
	}
	if currentHistory != nil && len(kept) < maxSlots && (standing == nil || currentHistory.Index != standing.Index) {
		kept = append(kept, *currentHistory)
	}
	// Fill any remaining slots with trailing additional checkpoints.
	for i := len(bps) - 1; i >= 0 && len(kept) < maxSlots; i-- {
		dup := false
		for _, k := range kept {
			if k.Index == bps[i].Index {
				dup = true
				break
			}
		}
		if !dup {
			kept = append(kept, bps[i])
		}
	}
	return dedupeBreakpoints(kept)
}

// PlanCheckpointsWithBridge applies Decision 001 checkpoint priority:
//  1. Prefer standing and current history checkpoints.
//  2. Deduplicate coincident positions.
//  3. When a prior surviving legal history boundary would fall outside the
//     profile's lookback window (0..LookbackLimit-1 hit; >=LookbackLimit needs
//     a bridge because the current block counts toward the 20-block search),
//     spend one available legal slot to mark that prior boundary itself.
//  4. Report a typed BridgeConstraint when a bridge cannot be placed.
func PlanCheckpointsWithBridge(in BridgePlanInput) BridgePlanResult {
	base := dedupeBreakpoints(in.BaseBreakpoints)
	res := BridgePlanResult{
		Breakpoints: base,
		BridgeIndex: -1,
		Constraint:  BridgeNone,
	}
	if in.MaxSlots <= 0 || len(in.Messages) == 0 {
		res.Breakpoints = nil
		res.Constraint = BridgeSlotLimit
		return res
	}
	if len(base) > in.MaxSlots {
		base = prioritizeStandingAndHistory(base, in.MaxSlots)
		res.Breakpoints = base
	}

	curHistIdx := -1
	for i := len(base) - 1; i >= 0; i-- {
		if base[i].Tier == api.PromptCacheTierHistory {
			curHistIdx = base[i].Index
			break
		}
	}
	if curHistIdx < 0 {
		res.Constraint = BridgePriorNotSurviving
		return res
	}

	priorIdx := -1
	if in.PriorBoundaryID != "" {
		for i, m := range in.Messages {
			if m.ID == in.PriorBoundaryID {
				priorIdx = i
				break
			}
		}
	} else if in.HasPriorBoundaryIndex && in.PriorBoundaryIndex >= 0 && in.PriorBoundaryIndex < len(in.Messages) {
		priorIdx = in.PriorBoundaryIndex
	}
	if priorIdx < 0 || priorIdx > curHistIdx {
		res.Constraint = BridgePriorNotSurviving
		return res
	}
	// Verify surviving projected prefix identity (not just ID alone) when digest is provided.
	if in.PriorPrefixDigest != ([sha256.Size]byte{}) {
		if projectedPrefixDigest(in.Messages[:priorIdx+1]) != in.PriorPrefixDigest {
			res.Constraint = BridgePriorNotSurviving
			return res
		}
	}
	if priorIdx == curHistIdx {
		res.Constraint = BridgeCoincidentBoundary
		return res
	}
	for _, bp := range base {
		if bp.Index == priorIdx {
			res.Constraint = BridgeCoincidentBoundary
			return res
		}
	}
	if in.MinPrefixTokens > 0 && in.PriorPrefixTokens > 0 && in.PriorPrefixTokens < in.MinPrefixTokens {
		res.Constraint = BridgeBelowMinPrefix
		return res
	}

	dist := collapsedPositionDistance(in.Messages, priorIdx, curHistIdx, in.CollapseLikeToolRuns)
	res.Distance = dist
	// PC02 lookupExplicitMarker counts the current block itself:
	// distances 0..(LookbackLimit-1) hit without a bridge; distance >= LookbackLimit
	// (e.g. 20 on Direct Claude) requires an explicit bridge on the prior boundary.
	// Routes with LookbackLimit == 0 (Nova) always require a bridge when dist > 0.
	if in.LookbackLimit > 0 && dist < in.LookbackLimit {
		res.Constraint = BridgeWithinLookback
		return res
	}
	if len(base) >= in.MaxSlots {
		res.Constraint = BridgeSlotLimit
		return res
	}
	priorMsg := in.Messages[priorIdx]
	if priorMsg.Content == "" && len(priorMsg.ToolCalls) == 0 && priorMsg.ToolResult == nil {
		res.Constraint = BridgeIneligiblePosition
		return res
	}

	bridgeBP := PromptCacheBreakpoint{
		Index:    priorIdx,
		Tier:     api.PromptCacheTierHistory,
		Lifetime: in.HistoryLifetime,
	}
	combined := dedupeBreakpoints(append(append([]PromptCacheBreakpoint(nil), base...), bridgeBP))
	res.Breakpoints = combined
	res.BridgeIndex = priorIdx
	res.Constraint = BridgeApplied
	res.UsedBridgeSlot = true
	return res
}

func collapsedPositionDistance(msgs []api.Message, priorIdx, curIdx int, collapseLikeToolRuns bool) int {
	if curIdx <= priorIdx || priorIdx < 0 || curIdx >= len(msgs) {
		return 0
	}
	dist := 0
	prevKind := ""
	for i := priorIdx + 1; i <= curIdx; i++ {
		m := msgs[i]
		kind := string(m.Role)
		if m.Role == api.MessageRoleAssistant && len(m.ToolCalls) > 0 {
			kind = "tool_use_run"
		} else if m.Role == api.MessageRoleTool {
			kind = "tool_result_run"
		}
		if collapseLikeToolRuns && (kind == "tool_use_run" || kind == "tool_result_run") && kind == prevKind {
			continue
		}
		dist++
		prevKind = kind
	}
	return dist
}
