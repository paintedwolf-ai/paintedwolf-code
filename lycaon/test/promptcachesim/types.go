// Package promptcachesim models resolved provider prompt-cache semantics over
// final adapter wire payloads for deterministic offline verification.
package promptcachesim

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
)

// Grammar identifies the wire transport grammar parsed by the simulator.
type Grammar string

const (
	GrammarAnthropicMessages     Grammar = "anthropic_messages"
	GrammarBedrockConverse       Grammar = "bedrock_converse"
	GrammarOpenAIChat            Grammar = "openai_chat"
	GrammarVertexGenerateContent Grammar = "vertex_generate_content"
	GrammarOllamaChat            Grammar = "ollama_chat"
	GrammarNativeGen             Grammar = "native_gen"
)

// LookupKind describes how a provider locates reusable cached prefixes.
type LookupKind string

const (
	// LookupExplicitLookback searches backward across up to LookbackLimit
	// collapsed positions from each explicit checkpoint (e.g. direct/Bedrock Claude).
	LookupExplicitLookback LookupKind = "explicit_lookback"
	// LookupExplicitExact matches only an exact prior checkpoint with no lookback (e.g. Bedrock Nova).
	LookupExplicitExact LookupKind = "explicit_exact"
	// LookupAutomaticPrefix matches prefixes automatically according to a named ResidencyScenario.
	LookupAutomaticPrefix LookupKind = "automatic_prefix"
	// LookupLocalKV reuses KV state on a local runner according to a named ResidencyScenario.
	LookupLocalKV LookupKind = "local_kv"
	// LookupNone performs no cross-request prompt caching.
	LookupNone LookupKind = "none"
)

// MarkerLocation names a wire section where a cache marker can appear.
type MarkerLocation string

const (
	LocationTools    MarkerLocation = "tools"
	LocationSystem   MarkerLocation = "system"
	LocationMessages MarkerLocation = "messages"
	LocationTopLevel MarkerLocation = "top_level"
)

// TTLRules defines the checkpoint lifetime rules for a resolved route/model.
type TTLRules struct {
	ExplicitAllowed     bool
	AllowedTTLs         []time.Duration
	FixedTTL            time.Duration
	DefaultTTL          time.Duration
	MonotonicDescending bool
	BareCheckpointOnly  bool
}

// TokenBounds records sourced minimum and maximum eligible prefix lengths.
// Known is false when the provider/model family does not publish bounds.
type TokenBounds struct {
	MinEligible int
	MaxEligible int // 0 means no documented upper cap
	Known       bool
	Source      string
}

// Namespace is the opaque isolation key for provider cache residency.
// Distinct routes, endpoints, models, accounts, workspaces, replicas, or
// cache-affecting controls never collide.
type Namespace struct {
	RouteID        string `json:"route_id"`
	Endpoint       string `json:"endpoint"`
	Model          string `json:"model"`
	AccountScope   string `json:"account_scope"`
	WorkspaceScope string `json:"workspace_scope"`
	ReplicaID      string `json:"replica_id"`
	ControlsDigest string `json:"controls_digest"`
}

// Key returns an opaque SHA-256 digest of the canonical namespace fields.
func (n Namespace) Key() string {
	raw, _ := json.Marshal(n)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ResidencyScenario explicitly labels deterministic assumptions for
// automatic-prefix and local-KV routes so tests never silently assume
// perfect affinity or undocumented behavior.
type ResidencyScenario struct {
	Name            string
	AffinityMode    string
	ColdAfter       time.Duration
	BlockSizeTokens int
	EvictionPolicy  string
	ReplicaCount    int
	StickyAffinity  bool
	Notes           string
}

// WireMarker describes one cache marker extracted from a final wire payload.
type WireMarker struct {
	TTL           time.Duration
	ExplicitTTL   bool
	Kind          string // e.g. "cache_control", "cache_point", "prompt_cache_breakpoint"
	Location      MarkerLocation
	PositionIndex int // index into ParsedRequest.Positions (-1 for top-level)
	Duplicate     bool
}

// WirePosition represents one ordered content unit in a parsed wire payload.
type WirePosition struct {
	Section        MarkerLocation
	BlockType      string
	CollapsedKind  string // "tool_use" or "tool_result" when collapsible; "" otherwise
	CollapsedIndex int    // provider lookback position index after collapsing tool runs
	FramingKey     string // canonical semantic envelope (section, role, tool_call_id, block type)
	ContentHash    string // canonical content digest excluding cache marker fields
	RawText        string // model-visible text for exact unit-based block splitting
	Tokens         int
	LegalForMarker bool
	Volatile       bool
	Marker         *WireMarker
}

// WireViolation reports a wire-grammar or profile-constraint error.
type WireViolation struct {
	Code     string
	Message  string
	Position int
	Blocking bool
}

// ParsedRequest is the normalized view of a final serialized wire request.
type ParsedRequest struct {
	Grammar              Grammar
	Model                string
	ControlsDigest       string
	Positions            []WirePosition
	Markers              []WireMarker
	TopLevelMarker       *WireMarker
	PromptCacheKey       string
	PromptCacheRetention string
	AffinityHeader       string
	AffinityValue        string
	KeepAlive            string
	TotalTokens          int
	Violations           []WireViolation
}

// HasBlockingViolation reports whether the provider would reject the request.
func (p *ParsedRequest) HasBlockingViolation() bool {
	if p == nil {
		return false
	}
	for _, v := range p.Violations {
		if v.Blocking {
			return true
		}
	}
	return false
}

// RequestTiming separates transport start, first-response publication,
// completion, and read-renewal access timestamps.
type RequestTiming struct {
	Start    time.Time
	Publish  time.Time
	Complete time.Time
	Access   time.Time
}

// Normalize fills omitted timestamps from fallback (typically clock.Now()).
func (t RequestTiming) Normalize(fallback time.Time) RequestTiming {
	if t.Start.IsZero() {
		t.Start = fallback
	}
	if t.Publish.IsZero() {
		t.Publish = t.Start
	}
	if t.Complete.IsZero() {
		t.Complete = t.Publish
	}
	if t.Access.IsZero() {
		t.Access = t.Start
	}
	return t
}

// EntryCause classifies why an interval was read, written, or left uncached.
type EntryCause string

const (
	CauseCacheHit            EntryCause = "cache_hit"
	CauseCold                EntryCause = "cold"
	CauseExpired             EntryCause = "expired"
	CauseEvicted             EntryCause = "evicted"
	CausePrefixChanged       EntryCause = "prefix_changed"
	CauseLookbackExceeded    EntryCause = "lookback_exceeded"
	CauseBelowMinimum        EntryCause = "below_minimum"
	CauseAboveMaximum        EntryCause = "above_maximum"
	CauseUnpublished         EntryCause = "unpublished_overlap"
	CauseUncachedTail        EntryCause = "uncached_tail"
	CauseNoCacheSupport      EntryCause = "no_cache_support"
	CauseAffinityMiss        EntryCause = "affinity_miss"
	CauseResidencyUnmodeled  EntryCause = "residency_unmodeled"
)

// IntervalRecord explains how one disjoint token range was billed.
type IntervalRecord struct {
	StartTokens    int
	EndTokens      int
	Bin            string // "read", "write", "uncached"
	TTL            time.Duration
	PrimaryCause   EntryCause
	SemanticCauses []EntryCause
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
