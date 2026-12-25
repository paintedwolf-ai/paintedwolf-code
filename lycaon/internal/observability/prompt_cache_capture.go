package observability

import (
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/debugpaths"
)

// PromptCacheScope separates independent prompt prefixes within a session.
type PromptCacheScope struct {
	SessionID      string `json:"session_id"`
	AgentID        string `json:"agent_id,omitempty"`
	ProviderID     string `json:"provider_id"`
	Model          string `json:"model"`
	CacheNamespace string `json:"cache_namespace,omitempty"`
	Purpose        string `json:"purpose,omitempty"`
}

// PromptCacheBreakCause classifies why a prompt source or physical cache
// interval changed or was written.
type PromptCacheBreakCause string

const (
	BreakCauseHostEdit          PromptCacheBreakCause = "host_edit"
	BreakCauseLawfulAppend      PromptCacheBreakCause = "lawful_append"
	BreakCauseDownstreamRewrite PromptCacheBreakCause = "unavoidable_downstream_rewrite"
	BreakCauseAuthorizedChange  PromptCacheBreakCause = "authorized_change"
	BreakCauseNamespaceChange   PromptCacheBreakCause = "namespace_change"
	BreakCauseExpiry            PromptCacheBreakCause = "expiry"
	BreakCauseInitialWrite      PromptCacheBreakCause = "initial_write"
	BreakCauseRefreshMiss       PromptCacheBreakCause = "refresh_miss"
	BreakCauseUnknown           PromptCacheBreakCause = "unknown"
)

// PromptCacheSemanticChange records one independent source-level change
// detected by comparing all surviving sources across all tiers.
// JSON retention contains bounded digests, ranges, and typed facts only.
type PromptCacheSemanticChange struct {
	Tier           string                `json:"tier"`
	SourceID       string                `json:"-"`
	SourceDigest   string                `json:"source_digest,omitempty"`
	RowKind        string                `json:"row_kind,omitempty"`
	OrdFrom        int64                 `json:"ord_from,omitempty"`
	OrdThrough     int64                 `json:"ord_through,omitempty"`
	Cause          PromptCacheBreakCause `json:"cause"`
	ReceiptKind    string                `json:"receipt_kind,omitempty"`
	ReceiptReason  string                `json:"receipt_reason,omitempty"`
	Unattributed   bool                  `json:"unattributed,omitempty"`
	PartialReceipt bool                  `json:"partial_receipt,omitempty"`
}

// PromptCachePhysicalWrite attributes one disjoint physical written token
// interval to the single earliest invalidating boundary responsible for it.
type PromptCachePhysicalWrite struct {
	Cause                     PromptCacheBreakCause `json:"cause"`
	BoundaryTier              string                `json:"boundary_tier,omitempty"`
	BoundaryID                string                `json:"-"`
	BoundaryDigest            string                `json:"boundary_digest,omitempty"`
	BoundaryPosition          int                   `json:"boundary_position,omitempty"`
	Tokens                    int                   `json:"tokens"`
	BillingBucket             string                `json:"billing_bucket,omitempty"`
	AttributionBasis          string                `json:"attribution_basis,omitempty"`
	ModeledBoundaryBytes      int                   `json:"modeled_boundary_bytes,omitempty"`
	ModeledDownstreamBytes    int                   `json:"modeled_downstream_bytes,omitempty"`
	DownstreamUnchangedBlocks int                   `json:"downstream_unchanged_blocks,omitempty"`
}

// PromptCacheWindow measures recent comparable requests, excluding cold starts.
type PromptCacheWindow struct {
	Requests      int     `json:"requests"`
	InputTokens   int     `json:"input_tokens"`
	ReadTokens    int     `json:"read_tokens"`
	WrittenTokens int     `json:"written_tokens"`
	ReadFraction  float64 `json:"read_fraction"`
}

// PromptCacheObservation contains counts and comparisons, never prompt content.
// Comparison describes host projection changes, not a provider-confirmed miss.
type PromptCacheObservation struct {
	PromptCacheScope
	Time            time.Time         `json:"ts"`
	CallID          string            `json:"call_id,omitempty"`
	AttemptID       string            `json:"attempt_id,omitempty"`
	DispatchSeq     uint64            `json:"dispatch_seq,omitempty"`
	PromptCache     string            `json:"prompt_cache"`
	Comparison      string            `json:"comparison"`
	StandingChanged bool              `json:"standing_changed,omitempty"`
	ToolsChanged    bool              `json:"tools_changed,omitempty"`
	ControlsChanged bool              `json:"controls_changed,omitempty"`
	HistoryChanged  bool              `json:"history_changed,omitempty"`
	IdleMS          int64             `json:"idle_ms,omitempty"`
	UsageReported   bool              `json:"usage_reported"`
	UsageIncomplete bool              `json:"usage_incomplete,omitempty"`
	InputTokens     int               `json:"input_tokens"`
	ReadTokens      int               `json:"read_tokens"`
	WrittenTokens   int               `json:"written_tokens"`
	Written1HTokens int               `json:"written_1h_tokens,omitempty"`
	Window          PromptCacheWindow `json:"window"`
	// Prefix reuse is measured on the serialized request, separately from the
	// provider's reported reads: a stable prefix does not prove a cache hit.
	PrefixMethod         string                      `json:"prefix_method,omitempty"`
	ModelInputBytes      int                         `json:"model_input_bytes,omitempty"`
	ReusablePrefixBytes  int                         `json:"reusable_prefix_bytes,omitempty"`
	ReusablePrefixTokens int                         `json:"reusable_prefix_tokens,omitempty"`
	FirstDifference      string                      `json:"first_difference,omitempty"`
	CutoffChange         string                      `json:"cutoff_change,omitempty"`
	CutoffChanges        int                         `json:"cutoff_changes,omitempty"`
	SemanticChanges      []PromptCacheSemanticChange `json:"semantic_changes,omitempty"`
	PhysicalWrites       []PromptCachePhysicalWrite  `json:"physical_writes,omitempty"`
	UnattributedEdits    int                         `json:"unattributed_edits,omitempty"`
	SerializationCount   int                         `json:"serialization_count,omitempty"`
	PhysicalAttemptCount int                         `json:"physical_attempt_count,omitempty"`
	LateResponse         bool                        `json:"late_response,omitempty"`
	Alert                string                      `json:"alert,omitempty"`
	Warn                 bool                        `json:"-"`
}

var (
	promptCacheObsOnce sync.Once
	promptCacheObsLog  *jsonlDebugLog
)

func initPromptCacheObservabilityLog() {
	if !LLMDebugEnabled() || llmCapture == nil {
		return
	}
	log, err := openJSONLDebugLogAt(debugpaths.FilePath(debugpaths.KindPromptCache))
	if err != nil {
		slog.Warn("prompt cache observability capture disabled", "err", err)
		return
	}
	promptCacheObsLog = log
}

func activePromptCacheObservabilityLog() *jsonlDebugLog {
	_ = activeLLMCaptureLog()
	promptCacheObsOnce.Do(func() {
		captureMu.Lock()
		defer captureMu.Unlock()
		initPromptCacheObservabilityLog()
	})
	captureMu.RLock()
	defer captureMu.RUnlock()
	return promptCacheObsLog
}

// LogPromptCacheObservability captures every observation in debug mode and
// warns once when a comparable window enters an alert state.
func LogPromptCacheObservability(entry PromptCacheObservation) {
	entry.SessionID = strings.TrimSpace(entry.SessionID)
	if entry.SessionID == "" {
		return
	}
	if entry.Warn {
		slog.Warn("prompt cache reads remain low across comparable requests", "session_id", entry.SessionID,
			"provider_id", entry.ProviderID, "model", entry.Model, "purpose", entry.Purpose,
			"call_id", entry.CallID, "prompt_cache", entry.PromptCache, "alert", entry.Alert,
			"requests", entry.Window.Requests, "input_tokens", entry.Window.InputTokens,
			"read_tokens", entry.Window.ReadTokens, "read_fraction", entry.Window.ReadFraction)
	}
	log := activePromptCacheObservabilityLog()
	if log != nil {
		log.write(entry)
	}
}
