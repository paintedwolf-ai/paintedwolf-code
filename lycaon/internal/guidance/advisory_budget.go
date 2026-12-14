package guidance

import (
	"context"
	"fmt"
	"strings"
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
)

// optionalPostInvokeWarnCodes is the explicit inventory of stock optional
// tool.post_invoke warn policies (category informational or advisory).
var optionalPostInvokeWarnCodes = map[string]bool{
	"COMMAND_SETTLED_PROCESSES":           true,
	"EDITORCONFIG_MISMATCH":               true,
	"GIT_NO_REPOSITORY_ON_WRITE_LEG":      true,
	"GREP_STOPPED_FILES":                  true,
	"HTTP_REQUEST_LOOPBACK_OTHER_SESSION": true,
	"HTTP_REQUEST_WEB_PAGE":               true,
	"OPTIONAL_PROTECTED_READ_WITHHELD":    true,
	"SECRET_REFERENCE_NOT_RESOLVED":       true,
	"SOURCE_ANALYSIS_UNAVAILABLE":         true,
	"SYNTAX_CHECK_OVERRIDDEN":             true,
}

// IsSourceNavigationNoteCode reports whether code is one of the source
// navigation note policies subject to the lower 240-byte ceiling.
func IsSourceNavigationNoteCode(code string) bool {
	switch strings.TrimSpace(code) {
	case "SOURCE_READ_CONTEXT", "SOURCE_WRITE_CALLS", "SOURCE_WRITE_IMPACT", "SOURCE_AREA_CONTEXT":
		return true
	default:
		return false
	}
}

// IsOptionalPostInvokeWarn reports whether a decision at anchor with effect,
// category, and code belongs to the optional inline post-invoke warn budget.
// Mandatory approvals, refusals, failure explanations, required remedies,
// recoverable/control-plane/expected_behavior policies, and other anchors
// stay outside the optional budget.
func IsOptionalPostInvokeWarn(anchor, effect, category, code string) bool {
	if strings.TrimSpace(anchor) != "tool.post_invoke" || strings.TrimSpace(effect) != "warn" {
		return false
	}
	if IsSourceNavigationNoteCode(code) {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(category)) {
	case "informational", "advisory":
		return true
	case "recoverable", "control-plane", "expected_behavior":
		return false
	case "":
		return optionalPostInvokeWarnCodes[strings.TrimSpace(code)]
	default:
		return false
	}
}

// OptionalPostInvokeCeiling returns the per-render UTF-8 byte ceiling for an
// optional post-invoke warning code.
func OptionalPostInvokeCeiling(code string) int {
	if IsSourceNavigationNoteCode(code) {
		return MaxSourceNavigationNoteBytes
	}
	return MaxOptionalPostInvokeWarnBytes
}

// OptionalPostInvokeWarnInventory returns the sorted inventory of stock
// optional tool.post_invoke warn policy codes.
func OptionalPostInvokeWarnInventory() []string {
	return []string{
		"COMMAND_SETTLED_PROCESSES",
		"EDITORCONFIG_MISMATCH",
		"GIT_NO_REPOSITORY_ON_WRITE_LEG",
		"GREP_STOPPED_FILES",
		"HTTP_REQUEST_LOOPBACK_OTHER_SESSION",
		"HTTP_REQUEST_WEB_PAGE",
		"OPTIONAL_PROTECTED_READ_WITHHELD",
		"SECRET_REFERENCE_NOT_RESOLVED",
		"SOURCE_ANALYSIS_UNAVAILABLE",
		"SOURCE_AREA_CONTEXT",
		"SOURCE_READ_CONTEXT",
		"SOURCE_WRITE_CALLS",
		"SYNTAX_CHECK_OVERRIDDEN",
	}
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

// SanitizeInlineDisplayToken escapes control, newline, bidi-override, and
// invalid UTF-8 bytes so malicious path or value characters cannot break
// inline advisory framing or inject fake headers, without splitting the name.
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
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		case isBidiControlRune(r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
		i += size
	}
	return b.String()
}

func isBidiControlRune(r rune) bool {
	return r == 0x061c || r == 0x200e || r == 0x200f ||
		(r >= 0x202a && r <= 0x202e) ||
		(r >= 0x2066 && r <= 0x2069)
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
