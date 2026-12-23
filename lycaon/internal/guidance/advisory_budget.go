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
	// source navigation notes.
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

// AdvisoryItems is the list an advisory names. Total is the known count and
// Complete reports whether the producer saw every item.
type AdvisoryItems struct {
	Names    []string
	Total    int
	Complete bool
}

// known is the count the list can vouch for.
func (l AdvisoryItems) known() int { return max(l.Total, len(l.Names)) }

// RenderAdvisoryItems renders summary with up to maxShown whole names and the
// count of the rest. It never splits a name.
func RenderAdvisoryItems(ctx context.Context, summary string, list AdvisoryItems, maxShown int) (string, error) {
	shown := make([]string, 0, len(list.Names))
	for _, name := range list.Names[:min(len(list.Names), max(maxShown, 0))] {
		shown = append(shown, SanitizeInlineDisplayToken(name))
	}
	return RenderGuidance(ctx, "advisory/items", map[string]any{
		"summary": summary, "shown": strings.Join(shown, ", "), "complete": list.Complete,
		"total": list.known(), "more": list.known() - len(shown),
	})
}

// AdvisoryDocument is the whole advisory kept for a later read.
type AdvisoryDocument struct {
	Code, Tool, Revision, Occurrence, Body string
	Items                                  AdvisoryItems
}

// RenderAdvisoryDocument renders the document stored behind a shortened advisory.
func RenderAdvisoryDocument(ctx context.Context, doc AdvisoryDocument) (string, error) {
	items := make([]string, 0, len(doc.Items.Names))
	for _, name := range doc.Items.Names {
		items = append(items, SanitizeInlineDisplayToken(name))
	}
	return RenderGuidance(ctx, "advisory/document", map[string]any{
		"code": doc.Code, "tool": doc.Tool, "revision": doc.Revision, "occurrence": doc.Occurrence,
		"body": strings.TrimSpace(doc.Body), "items": items, "complete": doc.Items.Complete,
		"total": doc.Items.known(), "more": doc.Items.known() - len(items),
	})
}

// StaticPolicyMessage returns a policy's authored message when it carries no
// observed value, and "" otherwise.
func StaticPolicyMessage(code string) string {
	cfg, err := LoadHintConfigStock()
	if err != nil {
		return ""
	}
	message := strings.TrimSpace(cfg.HintCodes[code].Message)
	if strings.Contains(message, "{{") || strings.Contains(message, "{%") {
		return ""
	}
	return message
}

// BoundRetentionDetail keeps the leading whole lines of fullText that fit
// maxBytes and reports whether that is all of it.
func BoundRetentionDetail(fullText string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(fullText) <= maxBytes {
		return fullText, true
	}
	// A line ending exactly at maxBytes leaves its newline just past it.
	end := strings.LastIndexByte(fullText[:maxBytes+1], '\n')
	if end < 0 {
		return "", false
	}
	return fullText[:end], false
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
