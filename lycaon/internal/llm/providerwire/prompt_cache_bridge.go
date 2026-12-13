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
	"github.com/lycaon/lycaon/internal/scopedstore"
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
// identity, projected prefix digest, prefix token count, and TTL expiry for one
// scoped agent/route/namespace.
type PriorBoundaryRecord struct {
	BoundaryID   string
	PrefixDigest [sha256.Size]byte
	PrefixTokens int
	ExpiresAt    time.Time
}

type priorBoundaryStore struct {
	mu      sync.Mutex
	records scopedstore.LRU[PriorBoundaryRecord]
}

var globalPriorBoundaryStore = &priorBoundaryStore{}

type explicitBridgeRules struct {
	MaxSlots             int
	LookbackLimit        int
	CollapseLikeToolRuns bool
	MinPrefixTokens      int
}

func explicitProfileBridgeRules(policy providerprofile.PromptCachePolicy, model string) explicitBridgeRules {
	id := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.Contains(id, "amazon.nova-"):
		return explicitBridgeRules{
			MaxSlots:             BedrockCacheCheckpointLimit,
			LookbackLimit:        0,
			CollapseLikeToolRuns: false,
			MinPrefixTokens:      1000,
		}
	case strings.Contains(id, "claude-") || strings.Contains(id, "anthropic.claude-") || policy.Profile == "anthropic":
		return explicitBridgeRules{
			MaxSlots:             AnthropicExplicitBreakpointLimit,
			LookbackLimit:        20,
			CollapseLikeToolRuns: true,
			MinPrefixTokens:      claudeMinEligibleTokens(id),
		}
	default:
		return explicitBridgeRules{
			MaxSlots:             AnthropicExplicitBreakpointLimit,
			LookbackLimit:        0,
			CollapseLikeToolRuns: false,
			MinPrefixTokens:      0,
		}
	}
}

func claudeMinEligibleTokens(modelID string) int {
	switch {
	case strings.Contains(modelID, "opus-4-6"), strings.Contains(modelID, "opus-4.6"),
		strings.Contains(modelID, "haiku-4-5"), strings.Contains(modelID, "haiku-4.5"):
		return 4096
	case strings.Contains(modelID, "sonnet-4-6"), strings.Contains(modelID, "sonnet-4.6"):
		return 2048
	case modelID != "":
		return 1024
	default:
		return 0
	}
}

func priorBoundaryScopeKey(providerID string, req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy) string {
	sess := strings.TrimSpace(req.Debug.SessionID)
	if sess == "" {
		return ""
	}
	agentID := strings.TrimSpace(req.Debug.AgentType)
	var cacheNS string
	if req.Provenance != nil {
		if id := strings.TrimSpace(req.Provenance.AgentID); id != "" {
			agentID = id
		}
		cacheNS = strings.TrimSpace(req.Provenance.CacheNamespace)
	}
	raw, _ := json.Marshal([7]string{
		sess,
		agentID,
		strings.TrimSpace(providerID),
		strings.TrimSpace(policy.Profile),
		strings.TrimSpace(req.Model),
		strings.TrimSpace(req.Debug.Purpose),
		cacheNS,
	})
	return string(raw)
}

func resolveCommittedHistoryIndex(req modelcall.CompletionRequest) int {
	histIdx := -1
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].PromptCacheBreakpoint == api.PromptCacheTierHistory {
			histIdx = i
			break
		}
	}
	if histIdx < 0 || req.Messages[histIdx].ID == "" {
		return -1
	}
	// When final adapter wire evidence is attached, confirm that the history
	// boundary message actually survived onto the wire payload.
	if req.Provenance != nil && len(req.Provenance.WireBlocks) > 0 {
		survived := false
		for _, wb := range req.Provenance.WireBlocks {
			for _, span := range wb.Sources {
				if span.MessageIndex == histIdx {
					survived = true
					break
				}
			}
			if survived {
				break
			}
		}
		if !survived {
			return -1
		}
	}
	return histIdx
}

func estimatePrefixTokens(req modelcall.CompletionRequest, endIdx int, usage modelcall.TokenUsage) int {
	if cached := usage.CacheReadInputTokens + usage.CacheCreationInputTokens; cached > 0 {
		return cached
	}
	if usage.PromptTokens > 0 {
		return usage.PromptTokens
	}
	if req.Provenance != nil && len(req.Provenance.WireBlocks) > 0 {
		bytes := 0
		for _, wb := range req.Provenance.WireBlocks {
			if wb.Section == modelcall.ModelInputSystem || wb.Section == modelcall.ModelInputTools {
				bytes += wb.ByteLen
				continue
			}
			for _, span := range wb.Sources {
				if span.MessageIndex >= 0 && span.MessageIndex <= endIdx {
					bytes += wb.ByteLen
					break
				}
			}
		}
		if bytes > 0 {
			return max(1, bytes/4)
		}
	}
	rawMsgs, _ := json.Marshal(req.Messages[:endIdx+1])
	rawTools, _ := json.Marshal(req.Tools)
	if total := len(rawMsgs) + len(rawTools); total > 0 {
		return max(1, total/4)
	}
	return 0
}

func recordCommittedHistoryBoundary(providerID string, req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy, usage modelcall.TokenUsage, finished time.Time) {
	policy = policy.ForModel(req.Model)
	key := priorBoundaryScopeKey(providerID, req, policy)
	if key == "" {
		return
	}
	histIdx := resolveCommittedHistoryIndex(req)
	if histIdx < 0 {
		return
	}
	ttl := policy.Lifetime.History.Duration()
	if ttl <= 0 {
		ttl = policy.StandingColdAfter()
	}
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	if finished.IsZero() {
		finished = time.Now().UTC()
	}
	rec := PriorBoundaryRecord{
		BoundaryID:   req.Messages[histIdx].ID,
		PrefixDigest: projectedRequestPrefixDigest(req, policy, histIdx),
		PrefixTokens: estimatePrefixTokens(req, histIdx, usage),
		ExpiresAt:    finished.Add(ttl),
	}
	globalPriorBoundaryStore.mu.Lock()
	globalPriorBoundaryStore.records.Store(key, rec)
	globalPriorBoundaryStore.mu.Unlock()
}

// RecordCommittedHistoryBoundary records the last successful eligible history
// boundary (its durable ID and full projected prefix digest) for the scoped
// request so the next warm append can place a bridge checkpoint when the prior
// boundary leaves lookback.
func RecordCommittedHistoryBoundary(req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy) {
	recordCommittedHistoryBoundary("", req, policy, modelcall.TokenUsage{}, time.Now().UTC())
}

// ForgetCommittedHistoryBoundary removes the scoped prior history boundary.
func ForgetCommittedHistoryBoundary(providerID string, req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy) {
	key := priorBoundaryScopeKey(providerID, req, policy.ForModel(req.Model))
	if key == "" {
		return
	}
	globalPriorBoundaryStore.mu.Lock()
	globalPriorBoundaryStore.records.Delete(key)
	globalPriorBoundaryStore.mu.Unlock()
}

// ClearCommittedHistoryBoundaries resets process-local prior boundary state (used in tests).
func ClearCommittedHistoryBoundaries() {
	globalPriorBoundaryStore.mu.Lock()
	globalPriorBoundaryStore.records.Clear()
	globalPriorBoundaryStore.mu.Unlock()
}

func (s *priorBoundaryStore) lookup(key string, now time.Time) (PriorBoundaryRecord, bool) {
	if key == "" {
		return PriorBoundaryRecord{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records.Load(key)
	if !ok {
		return PriorBoundaryRecord{}, false
	}
	if !rec.ExpiresAt.IsZero() && !now.Before(rec.ExpiresAt) {
		s.records.Delete(key)
		return PriorBoundaryRecord{}, false
	}
	return rec, true
}

func projectedPrefixDigest(prefix []api.Message) [sha256.Size]byte {
	type row struct {
		ID        string
		Role      api.MessageRole
		Content   string
		Calls     []api.ToolCall
		Result    *api.ToolResult
		Artifacts []string
		Reasoning *api.ModelReasoning
	}
	rows := make([]row, len(prefix))
	for i, m := range prefix {
		rows[i] = row{
			ID:        m.ID,
			Role:      m.Role,
			Content:   m.Content,
			Calls:     cacheToolCalls(m.ToolCalls),
			Result:    cacheToolResult(m.ToolResult),
			Artifacts: m.ArtifactIDs,
			Reasoning: m.ModelReasoning,
		}
	}
	raw, _ := json.Marshal(rows)
	return sha256.Sum256(raw)
}

func projectedRequestPrefixDigest(req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy, endIdx int) [sha256.Size]byte {
	if endIdx < 0 || endIdx >= len(req.Messages) {
		return [sha256.Size]byte{}
	}
	type toolSchema struct {
		Name, Description string
		Args              map[string]any
	}
	tools := make([]toolSchema, len(req.Tools))
	for i, t := range req.Tools {
		tools[i] = toolSchema{Name: t.Name, Description: t.Description, Args: t.ArgsSchema}
	}
	payload := struct {
		MessagesDigest [sha256.Size]byte
		Tools          []toolSchema
		Policy         providerprofile.PromptCachePolicy
		Think          modelcall.ThinkLevel
		Override       *modelcall.ThinkingOverride
		Recovery       bool
		Format         *modelcall.ResponseFormat
	}{
		MessagesDigest: projectedPrefixDigest(req.Messages[:endIdx+1]),
		Tools:          tools,
		Policy:         policy.ForModel(req.Model),
		Think:          req.Think,
		Override:       req.ThinkingOverride,
		Recovery:       req.ReasoningRecovery,
		Format:         req.ResponseFormat,
	}
	raw, _ := json.Marshal(payload)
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
	// Request and Policy enable full request-prefix digest verification (tools,
	// tool calls/args, media, controls) when provided.
	Request *modelcall.CompletionRequest
	Policy  providerprofile.PromptCachePolicy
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
	if in.PriorPrefixDigest != ([sha256.Size]byte{}) {
		var curDigest [sha256.Size]byte
		if in.Request != nil {
			curDigest = projectedRequestPrefixDigest(*in.Request, in.Policy, priorIdx)
		} else {
			curDigest = projectedPrefixDigest(in.Messages[:priorIdx+1])
		}
		if curDigest != in.PriorPrefixDigest {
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
	if !isLegalBridgePosition(in.Messages[priorIdx]) {
		res.Constraint = BridgeIneligiblePosition
		return res
	}

	withBridge := append(slices.Clone(base), PromptCacheBreakpoint{
		Index:    priorIdx,
		Tier:     api.PromptCacheTierHistory,
		Lifetime: in.HistoryLifetime,
	})
	res.Breakpoints = dedupeBreakpoints(withBridge)
	res.BridgeIndex = priorIdx
	res.Constraint = BridgeApplied
	res.UsedBridgeSlot = true
	return res
}

func isLegalBridgePosition(m api.Message) bool {
	return m.Role != api.MessageRoleSystem
}

func collapsedPositionDistance(messages []api.Message, fromIdx, toIdx int, collapseLikeToolRuns bool) int {
	if toIdx <= fromIdx {
		return 0
	}
	if !collapseLikeToolRuns {
		return toIdx - fromIdx
	}
	dist := 0
	prevToolRun := false
	for i := fromIdx + 1; i <= toIdx; i++ {
		isToolResult := messages[i].Role == api.MessageRoleTool
		if isToolResult && prevToolRun {
			continue
		}
		dist++
		prevToolRun = isToolResult
	}
	return dist
}
