package modelcall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// MaxTrackedPhysicalAttempts bounds per-request physical attempt metadata.
const (
	MaxTrackedPhysicalAttempts = 32
	maxSanitizedHeaderLen      = 128
)

// AttemptOutcome describes the transport result of one physical provider send.
type AttemptOutcome string

const (
	AttemptOutcomeUnknown   AttemptOutcome = "unknown"
	AttemptOutcomeSucceeded AttemptOutcome = "succeeded"
	AttemptOutcomeFailed    AttemptOutcome = "failed"
	AttemptOutcomeCanceled  AttemptOutcome = "canceled"
)

// PhysicalAttemptObservation records bounded metadata for one physical HTTP
// send, independent of how many times the request was serialized.
// Only allowlisted control facts and digests are retained—never auth headers,
// arbitrary headers, raw URLs with credentials/queries, or prompt bodies.
type PhysicalAttemptObservation struct {
	AttemptSeq       int
	SerializationSeq int
	Dialect          WireDialect
	Endpoint         string
	Headers          map[string]string
	BodyDigest       [sha256.Size]byte
	BodyBytes        int
	StatusCode       int
	Outcome          AttemptOutcome
	Usage            *TokenUsage
	StartedAt        time.Time
	FinishedAt       time.Time
}

// AttemptOverflowSummary tracks physical attempts or late/unknown outcomes that
// could not be bound to a retained attempt entry, preserving aggregate counts
// without ever mutating an unrelated retained attempt.
type AttemptOverflowSummary struct {
	OverflowAttempts int
	UnboundOutcomes  int
	UnboundUsage     TokenUsage
}

type attemptCaptureContextKey struct{}
type attemptSeqSlotContextKey struct{}

// WithAttemptCapture binds a RequestControlCapture to ctx so transport-layer
// wrappers (such as Bedrock's HTTP client) can record actual SDK-serialized
// physical attempts.
func WithAttemptCapture(ctx context.Context, capture *RequestControlCapture) context.Context {
	if capture == nil {
		return ctx
	}
	return context.WithValue(ctx, attemptCaptureContextKey{}, capture)
}

// WithAttemptSeqSlot binds an atomic slot to ctx so HTTP retry loops can
// capture the exact physical attempt sequence ID of the winning transport send.
func WithAttemptSeqSlot(ctx context.Context) (context.Context, *atomic.Int64) {
	slot := &atomic.Int64{}
	return context.WithValue(ctx, attemptSeqSlotContextKey{}, slot), slot
}

// RecordAttemptSeqInContext stores seq into any slot bound by WithAttemptSeqSlot.
func RecordAttemptSeqInContext(ctx context.Context, seq int) {
	if ctx == nil || seq <= 0 {
		return
	}
	if slot, _ := ctx.Value(attemptSeqSlotContextKey{}).(*atomic.Int64); slot != nil {
		slot.Store(int64(seq))
	}
}

// StreamAttemptBinder binds streamed usage and final outcome to one exact
// physical attempt sequence ID exactly once when the stream terminates.
type StreamAttemptBinder struct {
	capture    *RequestControlCapture
	attemptSeq int
	once       sync.Once
	usage      TokenUsage
	hasUsage   bool
}

// NewStreamAttemptBinder creates a binder for one streaming physical attempt.
func NewStreamAttemptBinder(capture *RequestControlCapture, attemptSeq int) *StreamAttemptBinder {
	return &StreamAttemptBinder{capture: capture, attemptSeq: attemptSeq}
}

// ObserveUsage records the latest reported usage seen on the stream.
func (b *StreamAttemptBinder) ObserveUsage(u TokenUsage) {
	if b == nil || !u.Reported() {
		return
	}
	b.usage = u
	b.hasUsage = true
}

// Finish binds the final stream outcome and observed usage to attemptSeq
// exactly once. Partial, canceled, or failed streams mark usage incomplete.
func (b *StreamAttemptBinder) Finish(outcome AttemptOutcome) {
	if b == nil || b.capture == nil || b.attemptSeq <= 0 {
		return
	}
	b.once.Do(func() {
		if outcome == "" {
			outcome = AttemptOutcomeUnknown
		}
		var u *TokenUsage
		if b.hasUsage {
			cp := b.usage
			if outcome != AttemptOutcomeSucceeded {
				cp.Incomplete = true
			}
			u = &cp
		}
		b.capture.BindPhysicalAttemptUsage(b.attemptSeq, outcome, u)
	})
}

// AttemptCaptureFromContext retrieves the capture bound by WithAttemptCapture.
func AttemptCaptureFromContext(ctx context.Context) *RequestControlCapture {
	if ctx == nil {
		return nil
	}
	capture, _ := ctx.Value(attemptCaptureContextKey{}).(*RequestControlCapture)
	return capture
}

// allowedLiteralHeaders is the strict allowlist of non-sensitive protocol
// control headers retained as bounded strings.
var allowedLiteralHeaders = map[string]bool{
	"anthropic-version": true,
	"anthropic-beta":    true,
}

// allowedDigestedHeaders is the strict allowlist of cache-routing/affinity
// headers retained only as bounded opaque digests (never raw values).
var allowedDigestedHeaders = map[string]bool{
	"x-session-affinity":   true,
	"x-prompt-cache-key":   true,
	"x-litellm-session-id": true,
}

// SanitizeHeaders retains ONLY allowlisted cache-relevant protocol and affinity
// headers with strict length/digest bounds. Every other header (including auth,
// SigV4, custom X-Client-Key / X-Private-Context, etc.) is dropped.
func SanitizeHeaders(h http.Header) map[string]string {
	if len(h) == 0 {
		return nil
	}
	var out map[string]string
	for name, vals := range h {
		if len(vals) == 0 {
			continue
		}
		lower := strings.ToLower(strings.TrimSpace(name))
		val := strings.TrimSpace(strings.Join(vals, ", "))
		if val == "" {
			continue
		}
		if allowedLiteralHeaders[lower] {
			if len(val) > maxSanitizedHeaderLen {
				val = val[:maxSanitizedHeaderLen]
			}
			if out == nil {
				out = make(map[string]string)
			}
			out[http.CanonicalHeaderKey(lower)] = val
			continue
		}
		if allowedDigestedHeaders[lower] {
			sum := sha256.Sum256([]byte(val))
			if out == nil {
				out = make(map[string]string)
			}
			out[http.CanonicalHeaderKey(lower)] = "sha256:" + hex.EncodeToString(sum[:8])
		}
	}
	return out
}

// SanitizeEndpoint returns a bounded scheme://host route identifier with
// userinfo, query parameters, fragments, and raw private paths stripped.
// Distinct paths on the same host are distinguished by a short opaque digest.
func SanitizeEndpoint(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Host == "" {
		return ""
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme == "" {
		scheme = "https"
	}
	base := scheme + "://" + strings.ToLower(parsed.Host)
	if path := strings.TrimSpace(parsed.Path); path != "" && path != "/" {
		sum := sha256.Sum256([]byte(path))
		base += "/#" + hex.EncodeToString(sum[:6])
	}
	if len(base) > maxSanitizedHeaderLen {
		return base[:maxSanitizedHeaderLen]
	}
	return base
}

// RecordPhysicalAttempt records one physical HTTP send attempt and invokes the
// optional test-only RawAttemptObserver with the raw body if installed.
func (c *RequestControlCapture) RecordPhysicalAttempt(obs PhysicalAttemptObservation, rawBody []byte) int {
	if c == nil {
		return 0
	}
	obs.Endpoint = SanitizeEndpoint(obs.Endpoint)
	if len(rawBody) > 0 && obs.BodyDigest == ([sha256.Size]byte{}) {
		obs.BodyDigest = sha256.Sum256(rawBody)
		obs.BodyBytes = len(rawBody)
	}
	if obs.Outcome == "" {
		obs.Outcome = AttemptOutcomeUnknown
	}
	c.mu.Lock()
	c.physicalCount++
	obs.AttemptSeq = c.physicalCount
	if obs.SerializationSeq == 0 {
		obs.SerializationSeq = len(c.attempts)
	}
	if obs.Dialect == WireDialectUnknown {
		obs.Dialect = c.dialect
	}
	if len(c.physicalAttempts) < MaxTrackedPhysicalAttempts {
		c.physicalAttempts = append(c.physicalAttempts, obs)
	} else {
		c.overflow.OverflowAttempts++
	}
	observer := c.RawAttemptObserver
	c.mu.Unlock()
	if observer != nil {
		observer(obs, append([]byte(nil), rawBody...))
	}
	return obs.AttemptSeq
}

// BindPhysicalAttemptUsage binds provider-reported usage and final outcome to
// the exact retained physical attempt matching attemptSeq. If attemptSeq is
// unknown, non-positive, or overflowed past MaxTrackedPhysicalAttempts, no
// other retained attempt is mutated; the outcome and usage are recorded in
// OverflowSummary instead.
func (c *RequestControlCapture) BindPhysicalAttemptUsage(attemptSeq int, outcome AttemptOutcome, usage *TokenUsage) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if attemptSeq > 0 {
		for i := range c.physicalAttempts {
			if c.physicalAttempts[i].AttemptSeq == attemptSeq {
				if outcome != "" {
					c.physicalAttempts[i].Outcome = outcome
				}
				if usage != nil {
					u := *usage
					c.physicalAttempts[i].Usage = &u
				}
				return true
			}
		}
	}
	c.overflow.UnboundOutcomes++
	if usage != nil {
		c.overflow.UnboundUsage.Present = c.overflow.UnboundUsage.Present || usage.Present
		c.overflow.UnboundUsage.Incomplete = c.overflow.UnboundUsage.Incomplete || usage.Incomplete
		c.overflow.UnboundUsage.PromptTokens += usage.PromptTokens
		c.overflow.UnboundUsage.CompletionTokens += usage.CompletionTokens
		c.overflow.UnboundUsage.CacheReadInputTokens += usage.CacheReadInputTokens
		c.overflow.UnboundUsage.CacheCreationInputTokens += usage.CacheCreationInputTokens
		c.overflow.UnboundUsage.CacheCreation1HInputTokens += usage.CacheCreation1HInputTokens
	}
	return false
}

// OverflowSummary returns aggregate counts for overflowed attempts and unbound outcomes.
func (c *RequestControlCapture) OverflowSummary() AttemptOverflowSummary {
	if c == nil {
		return AttemptOverflowSummary{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.overflow
}

// SerializationCount returns how many times a request body was serialized.
func (c *RequestControlCapture) SerializationCount() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.attempts)
}

// PhysicalAttemptCount returns how many physical transport sends were attempted.
func (c *RequestControlCapture) PhysicalAttemptCount() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.physicalCount
}

// PhysicalAttempts returns a copy of all retained physical attempt observations.
func (c *RequestControlCapture) PhysicalAttempts() []PhysicalAttemptObservation {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]PhysicalAttemptObservation, len(c.physicalAttempts))
	for i, a := range c.physicalAttempts {
		cp := a
		if a.Headers != nil {
			cp.Headers = make(map[string]string, len(a.Headers))
			for k, v := range a.Headers {
				cp.Headers[k] = v
			}
		}
		if a.Usage != nil {
			u := *a.Usage
			cp.Usage = &u
		}
		out[i] = cp
	}
	return out
}
