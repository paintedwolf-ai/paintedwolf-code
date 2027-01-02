package providerwire

import (
	"crypto/sha256"
	"encoding/json"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/scopedstore"
)

// Diagnostic thresholds, never provider eligibility or host control decisions.
const (
	promptCacheWindowSize = 8
	promptCacheMinSamples = 3
	promptCacheMinInput   = 4096
)

type promptCacheSample struct{ input, read, written int }

type promptCacheSessionStats struct {
	selection                          modelcall.ToolSelection
	standingState                      modelcall.StandingState
	historyState                       modelcall.HistoryCutState
	standing, tools, controls, history [sha256.Size]byte
	historyCount                       int
	started, finished                  time.Time
	valid                              bool
	window                             [promptCacheWindowSize]promptCacheSample
	next, count                        int
	alert                              string
	prefix                             prefixBaseline
	ledger                             breakBaseline
	hasLedger                          bool
	dispatchSeq                        uint64
	lastAttemptID                      string
}

type promptCacheHitTracker struct {
	mu sync.Mutex
	// Bounded by session, agent, provider, model, and request purpose.
	sessions scopedstore.LRU[*promptCacheSessionStats]
}

var globalPromptCacheLedger = NewPromptCacheLedger()

// PromptCacheLedger provides an isolated per-caller prompt-cache break ledger
// backed by the same tracker semantics as production telemetry.
type PromptCacheLedger struct {
	tracker promptCacheHitTracker
}

// NewPromptCacheLedger returns a fresh isolated prompt-cache break ledger.
func NewPromptCacheLedger() *PromptCacheLedger {
	return &PromptCacheLedger{}
}

// Observe records one request dispatch against this ledger and returns its
// typed semantic-change and physical-write observation.
func (l *PromptCacheLedger) Observe(scope observability.PromptCacheScope, req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy, usage modelcall.TokenUsage, started, finished time.Time, failed bool) observability.PromptCacheObservation {
	return l.tracker.note(scope, req, policy, usage, started, finished, failed)
}

func (t *promptCacheHitTracker) note(scope observability.PromptCacheScope, req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy, usage modelcall.TokenUsage, started, finished time.Time, failed bool) observability.PromptCacheObservation {
	identity := cacheRequestIdentity(req, policy)
	if req.Provenance != nil {
		if scope.AgentID == "" && strings.TrimSpace(req.Provenance.AgentID) != "" {
			scope.AgentID = strings.TrimSpace(req.Provenance.AgentID)
		}
	}
	namespace := cacheNamespaceKey(scope, req, policy)
	scope.CacheNamespace = namespace
	isRefresh := req.IsCacheRefresh()

	var attemptID string
	var dispatchSeq uint64
	if req.Provenance != nil {
		attemptID = strings.TrimSpace(req.Provenance.AttemptID)
		dispatchSeq = req.Provenance.DispatchSeq
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	key := promptCacheScopeKey(scope)
	st, found := t.sessions.Load(key)
	if !found {
		st = &promptCacheSessionStats{}
	}
	out := observability.PromptCacheObservation{
		PromptCacheScope:     scope,
		CallID:               req.Debug.CallID,
		AttemptID:            attemptID,
		DispatchSeq:          dispatchSeq,
		Time:                 finished,
		PromptCache:          policy.Mode.WireValue(),
		UsageReported:        usage.Reported(),
		UsageIncomplete:      usage.Incomplete,
		InputTokens:          usage.PromptTokens,
		ReadTokens:           usage.CacheReadInputTokens,
		WrittenTokens:        usage.CacheCreationInputTokens,
		Written1HTokens:      usage.CacheCreation1HInputTokens,
		SerializationCount:   req.ControlCapture.SerializationCount(),
		PhysicalAttemptCount: req.ControlCapture.PhysicalAttemptCount(),
	}
	if found {
		out.StandingChanged = identity.standing != st.standing
		out.ToolsChanged = identity.tools != st.tools
		out.ControlsChanged = identity.controls != st.controls
		out.HistoryChanged = st.historyCount > len(identity.history) || st.historyCount > 0 && identity.history[st.historyCount-1] != st.history
		out.IdleMS = max(int64(0), started.Sub(st.started).Milliseconds())
	}
	var selection modelcall.ToolSelection
	var standingState modelcall.StandingState
	var historyState modelcall.HistoryCutState
	if req.Provenance != nil {
		selection = req.Provenance.ToolSelection
		standingState = req.Provenance.Standing
		historyState = req.Provenance.History
	}
	var historyTransitions []modelcall.PromptChangeReceipt
	if historyState.Present {
		var historyFacts modelcall.HistoryCutFacts
		historyFacts, historyTransitions = historyState.Transition(st.historyState, st.historyState.Present)
		req.Debug.HistoryCut = historyFacts
	}
	out.Comparison = cacheComparison(st, found, identity, policy, usage, started, failed, out)
	prefix := measurePrefixReuse(st.prefix, found, req, identity, policy.ModelIDNamespace, out)
	prefix.apply(&out)

	curSources, receipts, wireBlocks := resolveRequestProvenance(req)
	expired := found && policy.StandingColdAfter() > 0 && started.Sub(st.started) >= policy.StandingColdAfter()
	isRetry := identity.retried || (attemptID != "" && attemptID == st.lastAttemptID)
	isLate := found && (started.Before(st.started) || (dispatchSeq > 0 && st.dispatchSeq > 0 && dispatchSeq < st.dispatchSeq))
	out.LateResponse = isLate

	// Only adjacent dispatches can authorize tool or standing definition changes.
	isDispatchDerived := func(r modelcall.PromptChangeReceipt) bool {
		return r.Kind == modelcall.ReceiptToolSurfaceChange || r.Kind == modelcall.ReceiptStandingDecision
	}
	if slices.ContainsFunc(receipts, isDispatchDerived) {
		receipts = slices.DeleteFunc(slices.Clone(receipts), isDispatchDerived)
	}
	if transitions := selection.TransitionReceipts(st.selection, st.ledger.sources, curSources); len(transitions) > 0 {
		receipts = slices.Concat(receipts, transitions)
	}
	if standingTransitions := standingState.TransitionReceipts(st.standingState, st.ledger.sources, curSources); len(standingTransitions) > 0 {
		receipts = slices.Concat(receipts, standingTransitions)
	}
	if len(historyTransitions) > 0 {
		receipts = slices.Concat(receipts, historyTransitions)
	}
	changes, writes, unattributed := evaluateBreakLedger(
		st.ledger, st.hasLedger, curSources, receipts, wireBlocks, policy, namespace,
		out.ControlsChanged, isRefresh, expired, usage,
	)
	out.SemanticChanges = changes
	out.PhysicalWrites = writes
	out.UnattributedEdits = unattributed

	if !isLate {
		if out.Comparison == "comparable" {
			st.window[st.next] = promptCacheSample{usage.PromptTokens, usage.CacheReadInputTokens, usage.CacheCreationInputTokens}
			st.next = (st.next + 1) % promptCacheWindowSize
			st.count = min(st.count+1, promptCacheWindowSize)
		} else {
			st.window, st.next, st.count = [promptCacheWindowSize]promptCacheSample{}, 0, 0
		}
	}
	out.Window = st.summary()
	out.Alert = cacheWindowAlert(out.Window)
	out.Warn = !isLate && out.Alert != "" && out.Alert != st.alert

	// A late completion, retry, refresh, or failed/unreported attempt cannot
	// overwrite the committed foreground history baseline.
	if !found || !isLate {
		if !isRetry && !isRefresh {
			st.standing, st.tools, st.controls = identity.standing, identity.tools, identity.controls
			st.historyCount = len(identity.history)
			if st.historyCount > 0 {
				st.history = identity.history[st.historyCount-1]
			}
			st.started, st.finished = started, finished
			st.prefix = prefix.baseline
			st.valid = identity.valid && !identity.retried && !failed && usage.Reported() && !usage.Incomplete
			if !failed && usage.Reported() && !usage.Incomplete {
				st.ledger = newBreakBaseline(curSources, wireBlocks, namespace, identity.controls)
				st.selection = maps.Clone(selection)
				st.standingState = standingState.Baseline()
				if historyState.Present {
					st.historyState = historyState.Clone()
				}
				st.hasLedger = true
				if dispatchSeq > 0 {
					st.dispatchSeq = dispatchSeq
				}
				if attemptID != "" {
					st.lastAttemptID = attemptID
				}
				if policy.Mode == providerprofile.PromptCacheExplicitBreakpoints {
					recordCommittedHistoryBoundary(scope.ProviderID, req, policy, usage, finished)
				}
			}
		}
	}
	if !isLate {
		st.alert = out.Alert
	}
	t.sessions.Store(key, st)
	return out
}

func cacheComparison(st *promptCacheSessionStats, found bool, identity promptCacheIdentity, policy providerprofile.PromptCachePolicy, usage modelcall.TokenUsage, started time.Time, failed bool, out observability.PromptCacheObservation) string {
	switch {
	case policy.Mode == providerprofile.PromptCacheLocalKV:
		return "local_kv"
	case !policy.Mode.Caches():
		return "uncached"
	case failed:
		return "request_failed"
	case !usage.Reported() || usage.Incomplete:
		return "usage_unavailable"
	case !identity.valid:
		return "identity_unavailable"
	case identity.retried:
		return "multiple_attempts"
	case !found:
		return "first_request"
	case started.Before(st.finished):
		return "overlapping_requests"
	case !st.valid:
		return "baseline_unavailable"
	case out.StandingChanged || out.ToolsChanged || out.ControlsChanged:
		return "prefix_changed"
	case policy.StandingColdAfter() > 0 && started.Sub(st.started) >= policy.StandingColdAfter():
		return "idle"
	case out.HistoryChanged:
		return "history_changed"
	default:
		return "comparable"
	}
}

func (st *promptCacheSessionStats) summary() observability.PromptCacheWindow {
	out := observability.PromptCacheWindow{Requests: st.count}
	for _, sample := range st.window {
		out.InputTokens += sample.input
		out.ReadTokens += sample.read
		out.WrittenTokens += sample.written
	}
	if out.InputTokens > 0 {
		out.ReadFraction = float64(out.ReadTokens) / float64(out.InputTokens)
	}
	return out
}

func cacheWindowAlert(window observability.PromptCacheWindow) string {
	if window.Requests < promptCacheMinSamples || window.InputTokens < window.Requests*promptCacheMinInput {
		return ""
	}
	if window.ReadTokens == 0 {
		return "no_reads_reported"
	}
	if window.ReadFraction < 0.1 {
		return "low_read_fraction"
	}
	return ""
}

// Local evaluation time is an observation, not evidence of a cache hit.
func NoteOllamaPromptEvalDuration(scope observability.PromptCacheScope, durationNs int64) {
	if strings.TrimSpace(scope.SessionID) == "" || durationNs <= 0 {
		return
	}
	slog.Debug("ollama prompt evaluation", "session_id", scope.SessionID, "provider_id", scope.ProviderID,
		"model", scope.Model, "purpose", scope.Purpose, "duration_ns", durationNs)
}

func promptCacheScopeKey(scope observability.PromptCacheScope) string {
	key, _ := json.Marshal([5]string{scope.SessionID, scope.AgentID, scope.ProviderID, scope.Model, scope.Purpose}) //nolint:errchkjson // String arrays always encode.
	return string(key)
}

func PromptCacheScope(providerID, model string, debug modelcall.RequestDebug) observability.PromptCacheScope {
	return observability.PromptCacheScope{
		SessionID:  debug.SessionID,
		AgentID:    debug.AgentType,
		ProviderID: providerID,
		Model:      model,
		Purpose:    debug.Purpose,
	}
}
