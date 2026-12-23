package sourcenav

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/guidance"
)

// sanitizeDisplay escapes control characters, bidi/invisible format characters,
// line/paragraph separators, invalid UTF-8 bytes, and markdown backticks, and
// keeps valid whitespace.
func sanitizeDisplay(raw string) string {
	if raw == "" {
		return ""
	}
	safe := guidance.SanitizeInlineDisplayToken(raw)
	return strings.ReplaceAll(safe, "`", `\x60`)
}

// Each line is one complete alternative from the active pack. Render once
// per observation and verify each candidate against actual final OAR framing
// within available bytes (at most guidance.MaxSourceNavigationNoteBytes). Never truncate a fact.
func fitSummary(ctx context.Context, policyCode, ref string, data map[string]any, available int) string {
	if ctx.Err() != nil || available <= 0 {
		return ""
	}
	if available > guidance.MaxSourceNavigationNoteBytes {
		available = guidance.MaxSourceNavigationNoteBytes
	}
	block, err := guidance.RenderGuidance(ctx, ref, data)
	if err != nil || ctx.Err() != nil {
		return ""
	}
	for line := range strings.Lines(block) {
		candidate := strings.TrimSpace(line)
		if candidate == "" || !utf8.ValidString(candidate) {
			continue
		}
		framed, err := guidance.RenderPolicyCopy(ctx, policyCode, "warn", map[string]string{"what": candidate}, nil)
		if err != nil || ctx.Err() != nil {
			return ""
		}
		if len(framed) <= available && utf8.ValidString(framed) {
			return candidate
		}
	}
	return ""
}
