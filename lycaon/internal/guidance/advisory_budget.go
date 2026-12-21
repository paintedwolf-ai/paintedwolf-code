package guidance

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lycaon/lycaon/pkg/api"
)

const (
	// MaxOptionalPostInvokeWarnBytes is the shared UTF-8 byte ceiling for each
	// optional tool.post_invoke warn render, including framing and pointers.
	MaxOptionalPostInvokeWarnBytes = 600

	// MaxCombinedOptionalPostInvokeWarnBytes is the shared UTF-8 byte ceiling for
	// combined inline optional tool.post_invoke warn text per tool result,
	// including framing, separators, and pointers.
	MaxCombinedOptionalPostInvokeWarnBytes = 1200

	// MaxSourceNavigationNoteBytes is the lower UTF-8 byte ceiling for optional
	// source navigation notes (CT04).
	MaxSourceNavigationNoteBytes = 240

	// MaxAdvisoryDetailRetentionBytes caps each retained overflow advisory detail
	// blob and evidence record so producer lists cannot grow without bound.
	MaxAdvisoryDetailRetentionBytes = 64 << 10

	// MaxAdvisoryProducerListItems bounds producer-collected lists before
	// rendering or retention.
	MaxAdvisoryProducerListItems = 256

	// SourceNavigationNoteEmit is the x-paintedwolf-emit provenance channel
	// declared by source navigation note policies subject to the lower 240-byte
	// ceiling.
	SourceNavigationNoteEmit = "guard:source_nav"
)

// IsSourceNavigationNoteEmit reports whether emit is the provenance channel for
// source navigation note policies subject to the lower 240-byte ceiling.
func IsSourceNavigationNoteEmit(emit string) bool {
	return strings.TrimSpace(emit) == SourceNavigationNoteEmit
}

// IsOptionalPostInvokeWarn reports whether a decision at anchor with effect,
// category, and emit belongs to the optional inline post-invoke warn budget:
// an informational or advisory tool.post_invoke warning, or a source note.
// Every other category, including an undeclared one, stays outside the budget.
func IsOptionalPostInvokeWarn(anchor, effect, category, emit string) bool {
	if strings.TrimSpace(anchor) != "tool.post_invoke" || strings.TrimSpace(effect) != "warn" {
		return false
	}
	if IsSourceNavigationNoteEmit(emit) {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(category)) {
	case "informational", "advisory":
		return true
	default:
		return false
	}
}

// OptionalPostInvokeCeiling returns the per-render UTF-8 byte ceiling for an
// optional post-invoke warning with the given emit provenance channel.
func OptionalPostInvokeCeiling(emit string) int {
	if IsSourceNavigationNoteEmit(emit) {
		return MaxSourceNavigationNoteBytes
	}
	return MaxOptionalPostInvokeWarnBytes
}

// AdvisoryBudget tracks combined UTF-8 bytes across optional inline
// tool.post_invoke warnings for one tool result.
type AdvisoryBudget struct {
	limit int
	used  int
	count int
}

// NewOptionalAdvisoryBudget creates a per-tool-result budget tracker.
// Non-positive limits default to MaxCombinedOptionalPostInvokeWarnBytes.
func NewOptionalAdvisoryBudget(limit int) *AdvisoryBudget {
	if limit <= 0 {
		limit = MaxCombinedOptionalPostInvokeWarnBytes
	}
	return &AdvisoryBudget{limit: limit}
}

// RemainingFor returns the maximum UTF-8 bytes available for the next optional
// warning body whose per-item ceiling (including its leading separator when
// needsSep is true) is itemCap.
func (b *AdvisoryBudget) RemainingFor(itemCap int, needsSep bool) int {
	sep := 0
	if needsSep {
		sep = 1
	}
	capBody := itemCap - sep
	if capBody <= 0 {
		return 0
	}
	if b == nil {
		return capBody
	}
	avail := b.limit - b.used - sep
	if avail <= 0 {
		return 0
	}
	if avail > capBody {
		return capBody
	}
	return avail
}

// Record charges rendered (plus 1 byte for its leading separator when needsSep
// is true) against the combined budget.
func (b *AdvisoryBudget) Record(rendered string, needsSep bool) {
	if b == nil || rendered == "" {
		return
	}
	if needsSep {
		b.used++
	}
	b.used += len(rendered)
	b.count++
}

// Used returns total UTF-8 bytes consumed by optional inline warnings so far.
func (b *AdvisoryBudget) Used() int {
	if b == nil {
		return 0
	}
	return b.used
}

// Limit returns the configured combined UTF-8 byte ceiling.
func (b *AdvisoryBudget) Limit() int {
	if b == nil {
		return MaxCombinedOptionalPostInvokeWarnBytes
	}
	return b.limit
}

// Count returns how many optional inline warnings were recorded.
func (b *AdvisoryBudget) Count() int {
	if b == nil {
		return 0
	}
	return b.count
}

// SanitizeInlineDisplayToken escapes control characters (C0, DEL, C1), format
// characters (bidi controls, zero-width characters), line and paragraph
// separators, and invalid UTF-8 bytes as ASCII escapes, so malicious path or
// value characters cannot break inline advisory framing, inject fake headers,
// or hide text, without splitting the name.
func SanitizeInlineDisplayToken(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			fmt.Fprintf(&b, `\x%02x`, s[i])
			i++
			continue
		}
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x80 && unicode.IsControl(r):
			fmt.Fprintf(&b, `\x%02x`, r)
		case unsafeInlineRune(r) && r <= 0xffff:
			fmt.Fprintf(&b, `\u%04x`, r)
		case unsafeInlineRune(r):
			fmt.Fprintf(&b, `\U%08x`, r)
		default:
			b.WriteRune(r)
		}
		i += size
	}
	return b.String()
}

// unsafeInlineRune reports runes that change or hide inline layout: controls,
// format characters, and line or paragraph separators.
func unsafeInlineRune(r rune) bool {
	return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
}

// FormatBoundedList renders up to maxShown whole sanitized items with a
// truthful count suffix. It never splits an item name and never fabricates a
// total when complete is false.
func FormatBoundedList(items []string, total int, complete bool, maxShown int) string {
	if maxShown < 0 {
		maxShown = 0
	}
	shownCount := len(items)
	if shownCount > maxShown {
		shownCount = maxShown
	}
	shown := make([]string, 0, shownCount)
	for i := 0; i < shownCount; i++ {
		shown = append(shown, SanitizeInlineDisplayToken(items[i]))
	}
	if !complete {
		if len(shown) == 0 {
			return "multiple items (incomplete coverage)"
		}
		return strings.Join(shown, ", ") + " (+more; incomplete coverage)"
	}
	knownTotal := total
	if knownTotal < len(items) {
		knownTotal = len(items)
	}
	if len(shown) == knownTotal && len(shown) > 0 {
		return strings.Join(shown, ", ")
	}
	if len(shown) == 0 {
		if knownTotal == 1 {
			return "1 item"
		}
		return fmt.Sprintf("%d items", knownTotal)
	}
	omitted := knownTotal - len(shown)
	return fmt.Sprintf("%s (+%d more of %d)", strings.Join(shown, ", "), omitted, knownTotal)
}

const retentionCapNotice = "\n[detail capped at retention limit; partial coverage]"
const retentionExceedNotice = "[detail exceeds retention limit; partial coverage]"

// BoundRetentionDetail caps retained overflow detail at maxBytes UTF-8 bytes
// on whole-line boundaries, never splitting a name or multibyte rune.
func BoundRetentionDetail(fullText string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(fullText) <= maxBytes {
		return fullText, true
	}
	budget := maxBytes - len(retentionCapNotice)
	if budget <= 0 {
		if len(retentionExceedNotice) <= maxBytes {
			return retentionExceedNotice, false
		}
		return "", false
	}
	lines := strings.Split(fullText, "\n")
	var b strings.Builder
	kept := 0
	for _, line := range lines {
		sep := 0
		if kept > 0 {
			sep = 1
		}
		if b.Len()+sep+len(line) > budget {
			break
		}
		if sep > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
		kept++
	}
	if kept == 0 {
		if len(retentionExceedNotice) <= maxBytes {
			return retentionExceedNotice, false
		}
		return "", false
	}
	b.WriteString(retentionCapNotice)
	return b.String(), false
}

// AdvisoryDeliveryMeta binds an optional post-invoke warning delivery to the
// current session, turn, caller, revision, occurrence, output namespace, and shared budget.
type AdvisoryDeliveryMeta struct {
	SessionID         string
	TurnID            string
	CallerID          string
	ProjectID         string
	ToolName          string
	ToolCallID        string
	OccurrenceKey     string
	Revision          string
	SessionOutputDir  string
	Budget            *AdvisoryBudget
	HasRaisedFeedback bool
	RaisedSubject     *api.FeedbackSubject
}

type advisoryDeliveryMetaKey struct{}
type turnIDContextKey struct{}

// WithTurnID attaches the active coordinator turn ID to ctx so nested tool
// execution and post-invoke policy evaluation share the real turn identity.
func WithTurnID(ctx context.Context, turnID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, turnIDContextKey{}, strings.TrimSpace(turnID))
}

// TurnIDFromContext extracts the active coordinator turn ID from ctx.
func TurnIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(turnIDContextKey{}).(string)
	return strings.TrimSpace(id)
}

// WithAdvisoryDeliveryMeta attaches per-invocation advisory delivery metadata.
func WithAdvisoryDeliveryMeta(ctx context.Context, meta AdvisoryDeliveryMeta) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, advisoryDeliveryMetaKey{}, meta)
}

// AdvisoryDeliveryMetaFromContext extracts advisory delivery metadata from ctx.
func AdvisoryDeliveryMetaFromContext(ctx context.Context) AdvisoryDeliveryMeta {
	if ctx == nil {
		return AdvisoryDeliveryMeta{}
	}
	meta, _ := ctx.Value(advisoryDeliveryMetaKey{}).(AdvisoryDeliveryMeta)
	return meta
}
