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
	BridgeAboveMaxPrefix     BridgeConstraint = "above_max_prefix"
)

// PriorBoundaryRecord holds the last successful eligible history boundary
// identity, projected prefix digest, confirmed cached token count, and TTL
// expiry for one scoped agent/route/namespace.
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

func priorBoundaryNow() time.Time {
	return time.Now().UTC()
}

type explicitBridgeRules struct {
	MaxSlots             int
	LookbackLimit        int
	CollapseLikeToolRuns bool
	MinPrefixTokens      int
	MaxPrefixTokens      int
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
			MaxPrefixTokens:      20000,
		}
	case strings.Contains(id, "claude-") || strings.Contains(id, "anthropic.claude-") || policy.Profile == "anthropic":
		return explicitBridgeRules{
			MaxSlots:             AnthropicExplicitBreakpointLimit,
			LookbackLimit:        20,
			CollapseLikeToolRuns: true,
			MinPrefixTokens:      claudeMinEligibleTokens(model),
		}
	case policy.Profile == "openai" || policy.Marker == providerprofile.PromptCacheMarkerBreakpoint:
		return explicitBridgeRules{
			MaxSlots:             OpenAIExplicitBreakpointLimit,
			LookbackLimit:        0,
			CollapseLikeToolRuns: false,
		}
	default:
		return explicitBridgeRules{
			MaxSlots:             AnthropicExplicitBreakpointLimit,
			LookbackLimit:        0,
			CollapseLikeToolRuns: false,
		}
	}
}

func normalizeClaudeModelID(model string) string {
	id := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(id, "/"); idx >= 0 {
		id = id[idx+1:]
	}
	if idx := strings.LastIndex(id, "anthropic."); idx >= 0 {
		id = id[idx+len("anthropic."):]
	}
	return strings.ReplaceAll(id, ".", "-")
}

func matchesClaudeVersion(id, base string) bool {
	if id == base {
		return true
	}
	if !strings.HasPrefix(id, base) {
		return false
	}
	rest := id[len(base):]
	if rest == "-latest" || strings.HasPrefix(rest, ":") || strings.HasPrefix(rest, "-v") {
		return true
	}
	if len(rest) >= 9 && rest[0] == '-' {
		allDigits := true
		for i := 1; i <= 8; i++ {
			if rest[i] < '0' || rest[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits && (len(rest) == 9 || rest[9] == '-' || rest[9] == ':') {
			return true
		}
	}
	return false
}

// claudeMinEligibleTokens matches PC02's sourced Anthropic prompt-caching bounds
// exactly (unsourced Claude versions return 0 rather than guessing).
func claudeMinEligibleTokens(model string) int {
	id := normalizeClaudeModelID(model)
	if idx := strings.Index(id, "claude-"); idx > 0 {
		id = id[idx:]
	}
	switch {
	case matchesClaudeVersion(id, "claude-haiku-4-5") ||
		matchesClaudeVersion(id, "claude-opus-4-5") ||
		matchesClaudeVersion(id, "claude-opus-4-6"):
		return 4096
	case matchesClaudeVersion(id, "claude-sonnet-4-6") ||
		matchesClaudeVersion(id, "claude-3-5-haiku") ||
		matchesClaudeVersion(id, "claude-3-haiku"):
		return 2048
	case matchesClaudeVersion(id, "claude-sonnet-4-5") ||
		matchesClaudeVersion(id, "claude-sonnet-4") ||
		matchesClaudeVersion(id, "claude-opus-4-1") ||
		matchesClaudeVersion(id, "claude-opus-4") ||
		matchesClaudeVersion(id, "claude-3-7-sonnet") ||
		matchesClaudeVersion(id, "claude-3-5-sonnet") ||
		matchesClaudeVersion(id, "claude-3-opus"):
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
	scope := PromptCacheScope(strings.TrimSpace(providerID), strings.TrimSpace(req.Model), req.Debug)
	if req.Provenance != nil && strings.TrimSpace(req.Provenance.AgentID) != "" {
		scope.AgentID = strings.TrimSpace(req.Provenance.AgentID)
	}
	namespace := cacheNamespaceKey(scope, req, policy)
	credGen := ""
	if req.ControlCapture != nil {
		credGen = req.ControlCapture.CredentialGeneration()
	}
	raw, err := json.Marshal([10]string{
		sess,
		strings.TrimSpace(req.Debug.ParentSessionID),
		scope.AgentID,
		strings.TrimSpace(req.Debug.ProfileID),
		scope.ProviderID,
		strings.TrimSpace(policy.Profile),
		scope.Model,
		strings.TrimSpace(req.Debug.Purpose),
		namespace,
		credGen,
	})
	if err != nil {
		return ""
	}
	return string(raw)
}

func resolveCommittedHistoryIndex(req modelcall.CompletionRequest) (int, int) {
	// Fail closed when adapter capture is unavailable: without adapter-confirmed
	// wire marker placement, never record a committed history boundary.
	if req.ControlCapture == nil {
		return -1, 0
	}
	idx, id, count, ok := req.ControlCapture.LastEmittedHistoryBoundary()
	if !ok || idx < 0 || idx >= len(req.Messages) || req.Messages[idx].ID != id {
		return -1, 0
	}
	return idx, count
}

// confirmedHistoryCacheTokens verifies from unambiguous marker and provider
// usage evidence (never byte-length heuristics) that the targeted history
// boundary histIdx was actually cached. Ambiguous coverage declines to advance.
func confirmedHistoryCacheTokens(
	req modelcall.CompletionRequest,
	histIdx int,
	emittedHistoryMarkers int,
	policy providerprofile.PromptCachePolicy,
	usage modelcall.TokenUsage,
	prior PriorBoundaryRecord,
	hasPrior bool,
	curDigest [sha256.Size]byte,
) (int, bool) {
	// Require complete total PromptTokens and confirmed cached tokens. Missing
	// totals must never bypass coverage verification.
	cached := usage.CacheReadInputTokens + usage.CacheCreationInputTokens
	if usage.PromptTokens <= 0 || cached <= 0 {
		return 0, false
	}
	uncached := usage.PromptTokens - cached
	if uncached < 0 {
		return 0, false
	}

	standingTTL := policy.Lifetime.Standing.Duration()
	historyTTL := policy.Lifetime.History.Duration()
	dualTTL := standingTTL > historyTTL && historyTTL > 0
	has5MWrite := usage.CacheCreationInputTokens > 0 && (!dualTTL || usage.CacheCreationInputTokens > usage.CacheCreation1HInputTokens)
	sameAsPrior := hasPrior && prior.BoundaryID == req.Messages[histIdx].ID && prior.PrefixDigest == curDigest

	// Case A: No unmarked volatile tail after histIdx.
	// uncached == 0 proves 100% of messages through histIdx were cached.
	if histIdx == len(req.Messages)-1 {
		if uncached != 0 {
			return 0, false
		}
		if sameAsPrior {
			return cached, true
		}
		if !has5MWrite {
			return 0, false
		}
		return cached, true
	}

	// Case B: Nonempty volatile tail after histIdx.
	// Provider usage reports a single uncached input_tokens total covering both
	// any uncached history suffix and the volatile tail. Only when histIdx is
	// the SOLE 5m history checkpoint on a dual-TTL route AND strictly positive
	// 5m cache creation occurred can we prove unambiguously that histIdx itself
	// was written (because 1h standing writes land in CacheCreation1HInputTokens
	// and no earlier 5m bridge marker exists).
	if dualTTL && emittedHistoryMarkers == 1 && has5MWrite {
		return cached, true
	}
	return 0, false
}

func recordCommittedHistoryBoundary(providerID string, req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy, usage modelcall.TokenUsage, finished time.Time) {
	policy = policy.ForModel(req.Model)
	key := priorBoundaryScopeKey(providerID, req, policy)
	if key == "" {
		return
	}
	histIdx, emittedHistoryMarkers := resolveCommittedHistoryIndex(req)
	if histIdx < 0 {
		return
	}
	curDigest, ok := projectedRequestPrefixDigest(req, policy, histIdx)
	if !ok {
		return
	}
	prior, hasPrior := globalPriorBoundaryStore.lookup(key, priorBoundaryNow())
	cachedTokens, ok := confirmedHistoryCacheTokens(req, histIdx, emittedHistoryMarkers, policy, usage, prior, hasPrior, curDigest)
	if !ok {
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
		finished = priorBoundaryNow()
	}
	rec := PriorBoundaryRecord{
		BoundaryID:   req.Messages[histIdx].ID,
		PrefixDigest: curDigest,
		PrefixTokens: cachedTokens,
		ExpiresAt:    finished.Add(ttl),
	}
	globalPriorBoundaryStore.mu.Lock()
	globalPriorBoundaryStore.records.Store(key, rec)
	globalPriorBoundaryStore.mu.Unlock()
}

// ClearCommittedHistoryBoundaries drops process-local prior boundary state when
// provider/model planes reset.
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

func projectedPrefixDigest(prefix []api.Message) ([sha256.Size]byte, bool) {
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
	raw, err := json.Marshal(rows)
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256(raw), true
}

func projectedRequestPrefixDigest(req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy, endIdx int) ([sha256.Size]byte, bool) {
	if endIdx < 0 || endIdx >= len(req.Messages) {
		return [sha256.Size]byte{}, false
	}
	msgsDigest, ok := projectedPrefixDigest(req.Messages[:endIdx+1])
	if !ok {
		return [sha256.Size]byte{}, false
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
		MessagesDigest: msgsDigest,
		Tools:          tools,
		Policy:         policy.ForModel(req.Model),
		Think:          req.Think,
		Override:       req.ThinkingOverride,
		Recovery:       req.ReasoningRecovery,
		Format:         req.ResponseFormat,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256(raw), true
}

// ProjectedWirePosition describes one adapter-projected wire content block in
// prefix order (system blocks, then message blocks) so explicit-checkpoint
// lookback distance and marker representability follow the exact serialized
// wire sequence rather than logical api.Message row counts.
type ProjectedWirePosition struct {
	SourceIndex   int
	Section       string
	CollapsedKind string
	Markable      bool
}

// BridgePlanInput captures the resolved profile rules and prior surviving
// history boundary needed to decide whether a bridge checkpoint is required.
type BridgePlanInput struct {
	Messages             []api.Message
	ProjectedPositions   []ProjectedWirePosition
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
	MaxPrefixTokens       int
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
		switch bps[i].Tier {
		case api.PromptCacheTierStanding:
			bp := bps[i]
			standing = &bp
		case api.PromptCacheTierHistory:
			bp := bps[i]
			currentHistory = &bp
		default:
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
	var curDigest [sha256.Size]byte
	var digestOK bool
	if in.Request != nil {
		curDigest, digestOK = projectedRequestPrefixDigest(*in.Request, in.Policy, priorIdx)
	} else {
		curDigest, digestOK = projectedPrefixDigest(in.Messages[:priorIdx+1])
	}
	if !digestOK || (in.PriorPrefixDigest != ([sha256.Size]byte{}) && curDigest != in.PriorPrefixDigest) {
		res.Constraint = BridgePriorNotSurviving
		return res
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
	if in.MaxPrefixTokens > 0 && in.PriorPrefixTokens > in.MaxPrefixTokens {
		res.Constraint = BridgeAboveMaxPrefix
		return res
	}

	var dist int
	if len(in.ProjectedPositions) > 0 {
		priorPos := resolveMarkableWirePosition(in.ProjectedPositions, priorIdx)
		if priorPos < 0 || in.ProjectedPositions[priorPos].SourceIndex != priorIdx {
			res.Constraint = BridgeIneligiblePosition
			return res
		}
		curPos := resolveMarkableWirePosition(in.ProjectedPositions, curHistIdx)
		if curPos < 0 {
			res.Constraint = BridgeIneligiblePosition
			return res
		}
		if priorPos >= curPos {
			res.Constraint = BridgeCoincidentBoundary
			return res
		}
		for _, bp := range base {
			if resolveMarkableWirePosition(in.ProjectedPositions, bp.Index) == priorPos {
				res.Constraint = BridgeCoincidentBoundary
				return res
			}
		}
		collapsed := assignProjectedCollapsedIndices(in.ProjectedPositions, in.CollapseLikeToolRuns)
		dist = collapsed[curPos] - collapsed[priorPos]
	} else {
		dist = collapsedPositionDistance(in.Messages, priorIdx, curHistIdx, in.CollapseLikeToolRuns)
	}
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

func resolveMarkableWirePosition(positions []ProjectedWirePosition, msgIdx int) int {
	for i := len(positions) - 1; i >= 0; i-- {
		if positions[i].SourceIndex <= msgIdx && positions[i].Markable {
			return i
		}
	}
	return -1
}

func assignProjectedCollapsedIndices(positions []ProjectedWirePosition, collapseLikeToolRuns bool) []int {
	collapsed := make([]int, len(positions))
	for i := range positions {
		if i == 0 {
			collapsed[i] = 0
			continue
		}
		prev := positions[i-1]
		if collapseLikeToolRuns &&
			positions[i].CollapsedKind != "" &&
			positions[i].CollapsedKind == prev.CollapsedKind &&
			positions[i].Section == prev.Section {
			collapsed[i] = collapsed[i-1]
			continue
		}
		collapsed[i] = collapsed[i-1] + 1
	}
	return collapsed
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
