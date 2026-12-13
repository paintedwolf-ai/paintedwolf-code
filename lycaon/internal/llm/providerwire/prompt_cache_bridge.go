package providerwire

import (
	"slices"
	"time"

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
)

// BridgePlanInput captures the resolved profile rules and prior surviving
// history boundary needed to decide whether a bridge checkpoint is required.
type BridgePlanInput struct {
	Messages             []api.Message
	BaseBreakpoints      []PromptCacheBreakpoint
	MaxSlots             int
	LookbackLimit        int // 20 for Direct/Bedrock Claude; 0 for exact-only routes (Nova)
	CollapseLikeToolRuns bool
	PriorBoundaryID      string
	PriorBoundaryIndex   int // -1 when unknown
	HistoryLifetime      time.Duration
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
			// Prefer standing or longer TTL on coincident positions.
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

func hasVolatileTail(messages []api.Message, bps []PromptCacheBreakpoint) bool {
	if len(messages) == 0 {
		return false
	}
	if len(bps) == 0 {
		return false
	}
	return bps[len(bps)-1].Index < len(messages)-1
}

// PlanCheckpointsWithBridge applies Decision 001 checkpoint priority:
//  1. Prefer standing and current history checkpoints.
//  2. Deduplicate coincident positions.
//  3. When a prior surviving legal history boundary would fall outside the
//     profile's lookback window (or on a route without lookback), spend one
//     available legal slot to mark that prior boundary itself with equal TTL.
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
		base = TrailingPromptCacheBreakpoints(base, in.MaxSlots)
		res.Breakpoints = base
	}

	// Locate current history boundary (last history breakpoint).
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

	// Resolve prior surviving boundary index by durable ID first, then explicit index.
	priorIdx := -1
	if in.PriorBoundaryID != "" {
		for i, m := range in.Messages {
			if m.ID == in.PriorBoundaryID {
				priorIdx = i
				break
			}
		}
	} else if in.PriorBoundaryIndex >= 0 && in.PriorBoundaryIndex < len(in.Messages) {
		priorIdx = in.PriorBoundaryIndex
	}
	if priorIdx < 0 || priorIdx > curHistIdx {
		res.Constraint = BridgePriorNotSurviving
		return res
	}
	if priorIdx == curHistIdx {
		res.Constraint = BridgeCoincidentBoundary
		return res
	}
	// If already marked (e.g. coincident with standing boundary), no extra slot needed.
	for _, bp := range base {
		if bp.Index == priorIdx {
			res.Constraint = BridgeCoincidentBoundary
			return res
		}
	}

	dist := collapsedPositionDistance(in.Messages, priorIdx, curHistIdx, in.CollapseLikeToolRuns)
	res.Distance = dist
	// Inclusive lookback: Claude searches up to 20 positions backward from the
	// current checkpoint (distance <= 20 hits without a bridge; distance > 20
	// needs a bridge). Routes with LookbackLimit == 0 (Nova) always need an
	// exact bridge whenever dist > 0.
	if in.LookbackLimit > 0 && dist <= in.LookbackLimit {
		res.Constraint = BridgeWithinLookback
		return res
	}
	if len(base) >= in.MaxSlots {
		res.Constraint = BridgeSlotLimit
		return res
	}
	// Check that priorIdx is a legal non-empty cacheable message position.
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

// collapsedPositionDistance counts wire lookup positions between priorIdx
// (exclusive) and curIdx (inclusive). When collapseLikeToolRuns is true
// (Direct Claude), consecutive tool-use assistant turns or consecutive tool
// results collapse as a single run position rather than N positions.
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
