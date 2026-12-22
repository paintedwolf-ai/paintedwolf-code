// Package compaction fits, measures, and summarizes session context through an explicit summarizer contract.
package compaction

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/pkg/api"
)

// CompactionReport describes what compaction changed.
type CompactionReport struct {
	Continuation         *messageview.Continuation
	SynthesisSources     []ContextMessage
	TokensBefore         int
	TokensAfter          int
	ChunksCompacted      int
	SessionCompacted     bool
	CompactionGeneration int
	TargetTokens         int
	TargetMet            bool
	Reason               string
	SummaryFailure       error
	CacheHit             bool
	MeasurementMethod    string
	TextTokensBefore     int
	TextTokensAfter      int
}

// SessionInfo supplies session metadata for compaction snapshots.
type SessionInfo struct {
	ID                string
	PriorContinuation *messageview.Continuation
	// AgentType and ParentSessionID attribute worker summaries to their chat.
	AgentType              string
	ParentSessionID        string
	ProjectID              string
	ProjectDir             string
	SettingsRoots          []string
	HostDataDir            string
	MaxToolSpillBytes      int
	Posture                api.SessionPosture
	CompactionGeneration   int
	WorkingSetStartOrd     int64 // first ordinal excluded from summary pages
	Model                  string
	ProviderID             string
	ModelIDNamespace       providerkind.ModelIDNamespace
	ProviderNamespaceKnown bool
	LatestUserRequestID    string
	CurrentRequest         *api.Message
	Attempts               messageview.CompactionAttemptStore
	// RecallAvailable permits recall instructions in the continuation record.
	RecallAvailable  bool
	ChunkProjections messageview.ChunkProjectionStore
	// ReadSource loads a canonical row so synthesis can re-offer the prior
	// record's referenced sources; false means the row no longer exists.
	ReadSource func(ctx context.Context, messageID string) (api.Message, bool, error) `json:"-"`
	// ReadSourcesAfter returns canonical rows and the first unread ordinal, or zero.
	ReadSourcesAfter func(ctx context.Context, afterOrd, throughOrd int64, limit int) ([]api.Message, int64, error) `json:"-"`
	SessionAreas     projectroot.SessionAreas
	AreasForSession  func(sessionID string) projectroot.SessionAreas `json:"-"`
}

// SimpleCompactor implements tiered chunk-first then session summarization compaction.
type SimpleCompactor struct {
	cfg     CompactionConfig
	chunks  *ChunkCompactor
	summary Summarizer
	ranker  ContinuationRanker
}

// NewSimpleCompactor constructs a production compactor.
func NewSimpleCompactor(cfg CompactionConfig, summary Summarizer) *SimpleCompactor {
	if cfg.SessionMinSavingsTokens <= 0 {
		cfg.SessionMinSavingsTokens = 256
	}
	if cfg.MinSavingsPct <= 0 {
		cfg.MinSavingsPct = 10
	}
	if cfg.MaxContinuationSources <= 0 {
		cfg.MaxContinuationSources = DefaultCompactionConfig().MaxContinuationSources
	}
	return &SimpleCompactor{
		cfg:     cfg,
		chunks:  NewChunkCompactor(cfg, summary),
		summary: summary,
	}
}

// Compact compacts messages to fit maxTokens and returns a report.
func (c *SimpleCompactor) Compact(ctx context.Context, info SessionInfo, messages []ContextMessage, maxTokens int) (out []ContextMessage, report CompactionReport, err error) {
	ctx = withCompactionSession(ctx, info)
	out = append([]ContextMessage(nil), messages...)
	for i := range out {
		if info.LatestUserRequestID != "" && out[i].ID == info.LatestUserRequestID {
			out[i].ContextPinned = true
		}
	}
	report = CompactionReport{TokensBefore: EstimateMessagesTokens(messages), TargetTokens: maxTokens, CompactionGeneration: info.CompactionGeneration}
	defer func() {
		report.TokensAfter = EstimateMessagesTokens(out)
		report.TargetMet = maxTokens > 0 && report.TokensAfter <= maxTokens
		measurement, measureErr := measureCompactionPair(info, messages, out)
		report.TextTokensBefore, report.TextTokensAfter, report.MeasurementMethod = measurement.Before, measurement.After, measurement.Method
		if err == nil {
			err = measureErr
		}
		if err != nil {
			report.Reason = "failed"
		}
		slog.DebugContext(ctx, "compaction evaluated", "session_id", info.ID,
			"reason", report.Reason, "cache_hit", report.CacheHit,
			"target_tokens", report.TargetTokens, "target_met", report.TargetMet,
			"tokens_before", report.TokensBefore, "tokens_after", report.TokensAfter,
			"measurement_method", report.MeasurementMethod,
			"text_tokens_before", report.TextTokensBefore, "text_tokens_after", report.TextTokensAfter,
			"chunks_compacted", report.ChunksCompacted, "session_compacted", report.SessionCompacted)
	}()
	if !c.cfg.Enabled || maxTokens <= 0 {
		report.Reason = "disabled"
		return
	}
	if report.TokensBefore <= maxTokens {
		report.Reason = "under_target"
		return
	}
	out, report.ChunksCompacted = c.compactOversizedChunks(ctx, info, out, maxTokens)
	if EstimateMessagesTokens(out) <= maxTokens {
		report.Reason = "target_reached"
		return
	}
	reduction, err := c.compactSession(ctx, info, out, maxTokens)
	report.Continuation, report.Reason, report.CacheHit = reduction.continuation, reduction.reason, reduction.cacheHit
	report.SummaryFailure = reduction.summaryFailure
	if err != nil {
		return
	}
	if reduction.messages != nil {
		report.SynthesisSources = removedCompactionMessages(out, reduction.messages)
		out = reduction.messages
		report.SessionCompacted = true
	}
	return
}

func compactionReplacement(out, tail []ContextMessage, structured compactionSummary, summary string, areas projectroot.SessionAreas) []ContextMessage {
	checkpoint := ContextMessage{
		ID:           uuid.NewString(),
		Role:         string(api.MessageRoleUser),
		Content:      compactionCheckpointContent(),
		ContentParts: compactionCheckpointParts(),
		ContextMessageProvenance: ContextMessageProvenance{
			Origin:              api.MessageOriginHost,
			Authority:           api.ContentAuthorityNone,
			TrustTier:           api.ContentTrustTierTrusted,
			HostSecretRedaction: compactedHostSecretRedaction(out, tail),
		},
		ContextMessageCompaction: ContextMessageCompaction{
			CompactionCheckpoint: true,
		},
	}
	// The summary inherits the least-trusted tier of the removed content.
	summaryTier := compactedTrustFloor(out, tail)
	summaryMsg := ContextMessage{
		ID:      uuid.NewString(),
		Role:    string(api.MessageRoleAssistant),
		Content: summary,
		ContextMessageProvenance: ContextMessageProvenance{
			SourceContext: sourceref.MentionedWithAreas(structured.SourceContext, summary, areas),
			Origin:        api.MessageOriginModel,
			Authority:     api.ContentAuthorityNone,
			TrustTier:     summaryTier,
		},
		ContentParts: []api.MessageContentPart{{
			Content:   summary,
			Origin:    api.MessageOriginModel,
			Authority: api.ContentAuthorityNone,
			TrustTier: summaryTier,
			Source:    api.ContentSourceCompactionSummary,
		}},
	}

	return append([]ContextMessage{checkpoint, summaryMsg}, tail...)
}

// maxCompactedRedactionSpans bounds checkpoint redaction identities.
const maxCompactedRedactionSpans = 32

// compactedHostSecretRedaction deduplicates absorbed redactions by rule identity.
// Their original offsets are retained only as provenance.
func compactedHostSecretRedaction(all, tail []ContextMessage) *api.HostSecretRedactionMeta {
	absorbed := removedCompactionMessages(all, tail)
	type spanIdentity struct {
		rule  string
		kind  api.RedactionKind
		field string
	}
	seen := make(map[spanIdentity]struct{})
	var spans []api.RedactedSpan
	for _, msg := range absorbed {
		for _, span := range msg.HostSecretRedaction.SpanList() {
			id := spanIdentity{rule: span.RuleID, kind: span.Kind, field: span.Field}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			spans = append(spans, span)
			if len(spans) >= maxCompactedRedactionSpans {
				return api.NewHostSecretRedactionMeta(spans)
			}
		}
	}
	return api.NewHostSecretRedactionMeta(spans)
}

func compactionCheckpointContent() string {
	return "Prior conversation compacted. Continuation context follows."
}

func compactionCheckpointParts() []api.MessageContentPart {
	return []api.MessageContentPart{{Content: compactionCheckpointContent(), Origin: api.MessageOriginHost,
		Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted, Source: api.ContentSourceCompaction}}
}

func withCompactionSession(ctx context.Context, info SessionInfo) context.Context {
	return curationctx.WithSession(ctx, curationctx.Session{
		SessionID:       info.ID,
		Agent:           info.AgentType,
		ParentSessionID: info.ParentSessionID,
		ProjectID:       info.ProjectID,
		ProjectDir:      info.ProjectDir,
		SettingsRoots:   info.SettingsRoots,
	})
}

func (c *SimpleCompactor) compactOversizedChunks(ctx context.Context, info SessionInfo, messages []ContextMessage, maxTokens int) ([]ContextMessage, int) {
	candidates := MergeChunkCandidates(
		FindOversizedChunks(messages, c.cfg, nil),
		FindPromptTailToolChunks(messages, c.cfg, nil),
	)
	compacted := 0
	attempted := 0
	for _, ch := range candidates {
		if ctx.Err() != nil || attempted >= c.cfg.ChunkMaxPerPass || (maxTokens >= 0 && EstimateMessagesTokens(messages) <= maxTokens) {
			break
		}
		minSavings := c.cfg.ChunkMinSavingsTokens
		if ch.PromptTail {
			minSavings = c.cfg.ChunkProtectedMinSavingsTokens
		}
		savings := ch.Tokens - c.cfg.ChunkTargetTokens
		if savings < minSavings {
			continue
		}
		ch.HostDataDir = info.HostDataDir
		ch.MaxToolSpillBytes = info.MaxToolSpillBytes
		if len(ch.EvidenceHandles) == 0 {
			ch.EvidenceHandles = extractChunkHandles(messages[ch.MessageIndex])
		}
		projection := c.projectChunk(ctx, info, ch, messages[ch.MessageIndex], minSavings)
		if projection.Attempted {
			attempted++
		}
		if !projection.Accepted {
			continue
		}
		messages[ch.MessageIndex] = projection.Message
		compacted++
	}
	return messages, compacted
}

// CompactOversizedChunksOnly shrinks individual oversized messages without session summarization.
func (c *SimpleCompactor) CompactOversizedChunksOnly(ctx context.Context, info SessionInfo, messages []ContextMessage) ([]ContextMessage, int) {
	if !c.cfg.Enabled {
		return messages, 0
	}
	ctx = withCompactionSession(ctx, info)
	out := append([]ContextMessage(nil), messages...)
	return c.compactOversizedChunks(ctx, info, out, -1)
}

func retryCompactionProviderError(err error) bool {
	return errors.Is(err, failure.ErrProviderOutputTruncated) ||
		errors.Is(err, failure.ErrProviderEmptyCompletion) ||
		errors.Is(err, failure.ErrProviderContextTooSmall)
}

// compactedSources lists recallable rows absent from the full prompt.
func compactedSources(all, tail []ContextMessage) []CompactedSource {
	const maxSources = 16
	kept := retainedMessageIDs(tail)
	out := make([]CompactedSource, 0)
	seen := make(map[string]struct{})
	for _, msg := range all {
		_, inTail := kept[msg.ID]
		if inTail && msg.CompactedChunk == nil {
			continue
		}
		if !inTail && msg.CompactedChunk == nil && len(msg.EvidenceHandles) == 0 {
			continue
		}
		src := CompactedSource{
			Handles:   append([]string(nil), msg.EvidenceHandles...),
			Tool:      strings.TrimSpace(msg.ToolName),
			MessageID: strings.TrimSpace(msg.ID),
		}
		key := strings.Join(src.Handles, ",")
		if key == "" {
			key = "message:" + src.MessageID
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, src)
		if len(out) == maxSources {
			break
		}
	}
	return out
}

// alignCompactionTail removes tool results whose producing calls were dropped.
func alignCompactionTail(messages []ContextMessage) []ContextMessage {
	i := 0
	for i < len(messages) && messages[i].Role == string(api.MessageRoleTool) {
		i++
	}
	if i == 0 {
		out := make([]ContextMessage, len(messages))
		copy(out, messages)
		return out
	}
	return append([]ContextMessage(nil), messages[i:]...)
}

// EstimateTokens implements ContextCompactor.
func (c *SimpleCompactor) EstimateTokens(_ context.Context, text string) (int, error) {
	return tokenest.EstimateDefault(text), nil
}

// BudgetRemaining implements ContextCompactor.
func (c *SimpleCompactor) BudgetRemaining(_ context.Context, _ string, used int) (int, error) {
	return BudgetRemaining(c.cfg.TargetTokens, used), nil
}

// Config returns the active compaction configuration.
func (c *SimpleCompactor) Config() CompactionConfig {
	return c.cfg
}

// TruncateSummarizer is a deterministic fallback when lite model is unavailable.
type TruncateSummarizer struct{}

// Summarize returns a truncated excerpt as the summary.
func (TruncateSummarizer) Summarize(_ context.Context, _, userPrompt string, maxTokens int) (string, error) {
	return truncateHeadTail(userPrompt, maxTokens), nil
}

// ErrNoLiteProvider indicates that no lite model is configured.
var ErrNoLiteProvider = errors.New("no lite model configured")

// UnavailableSummarizer returns a failure without substitute content.
type UnavailableSummarizer struct{}

// Summarize returns ErrNoLiteProvider.
func (UnavailableSummarizer) Summarize(context.Context, string, string, int) (string, error) {
	return "", ErrNoLiteProvider
}

// compactedTrustFloor preserves the least-trusted tier of absorbed content.
func compactedTrustFloor(before, tail []ContextMessage) api.ContentTrustTier {
	kept := make(map[string]struct{}, len(tail))
	for _, msg := range tail {
		if id := strings.TrimSpace(msg.ID); id != "" {
			kept[id] = struct{}{}
		}
	}
	tiers := make([]api.ContentTrustTier, 0, len(before))
	for _, msg := range before {
		if id := strings.TrimSpace(msg.ID); id != "" {
			if _, ok := kept[id]; ok {
				continue
			}
		}
		tiers = append(tiers, msg.TrustTier)
		for _, part := range msg.ContentParts {
			tiers = append(tiers, part.TrustTier)
		}
	}
	if len(tiers) == 0 {
		// Nothing removed, so the summary restates nothing.
		return api.ContentTrustTierTrusted
	}
	return api.FloorTrustTier(tiers...)
}

// ContextCompactor compacts session message history for LLM calls.
type ContextCompactor interface {
	Compact(ctx context.Context, info SessionInfo, messages []ContextMessage, maxTokens int) ([]ContextMessage, CompactionReport, error)
	EstimateTokens(ctx context.Context, text string) (int, error)
	BudgetRemaining(ctx context.Context, sessionID string, used int) (int, error)
	Config() CompactionConfig
}

// WithConfig binds one attempt to the receiving session's budget.
func (c *SimpleCompactor) WithConfig(cfg CompactionConfig) *SimpleCompactor {
	out := NewSimpleCompactor(cfg, c.summary)
	out.ranker = c.ranker
	return out
}
