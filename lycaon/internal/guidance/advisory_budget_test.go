package guidance_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/guidance"
)

func TestIsOptionalPostInvokeWarnClassification(t *testing.T) {
	optionalInventory := []string{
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
	for _, code := range optionalInventory {
		if !guidance.IsOptionalPostInvokeWarn("tool.post_invoke", "warn", "informational", code) {
			t.Fatalf("expected %s to be optional at tool.post_invoke", code)
		}
		if !guidance.IsOptionalPostInvokeWarn("tool.post_invoke", "warn", "", code) {
			t.Fatalf("expected %s with empty category to fall back to optional inventory", code)
		}
		wantCeiling := guidance.MaxOptionalPostInvokeWarnBytes
		if guidance.IsSourceNavigationNoteCode(code) {
			wantCeiling = guidance.MaxSourceNavigationNoteBytes
		}
		if got := guidance.OptionalPostInvokeCeiling(code); got != wantCeiling {
			t.Fatalf("ceiling(%s) = %d, want %d", code, got, wantCeiling)
		}
	}
	for _, note := range []string{"SOURCE_READ_CONTEXT", "SOURCE_WRITE_CALLS", "SOURCE_WRITE_IMPACT", "SOURCE_AREA_CONTEXT"} {
		if !guidance.IsOptionalPostInvokeWarn("tool.post_invoke", "warn", "informational", note) {
			t.Fatalf("expected source note %s to be optional", note)
		}
		if got := guidance.OptionalPostInvokeCeiling(note); got != guidance.MaxSourceNavigationNoteBytes {
			t.Fatalf("ceiling(%s) = %d, want %d", note, got, guidance.MaxSourceNavigationNoteBytes)
		}
	}
	// Mandatory categories, blocking/nudging effects, and other anchors stay outside the optional budget.
	mandatoryCases := []struct {
		anchor, effect, category, code string
	}{
		{"tool.post_invoke", "warn", "recoverable", "SANDBOX_TRY_READ_PATH"},
		{"tool.post_invoke", "warn", "control-plane", "SANDBOX_TERMINAL_PATH_REFUSED"},
		{"tool.post_invoke", "warn", "expected_behavior", "DOOM_LOOP_REPEAT_WARN"},
		{"tool.post_invoke", "block", "informational", "GREP_STOPPED_FILES"},
		{"tool.post_invoke", "nudge", "informational", "GREP_STOPPED_FILES"},
		{"credential.assignment", "warn", "informational", "CREDENTIAL_CANDIDATE"},
		{"tool.pre_invoke", "warn", "informational", "GREP_STOPPED_FILES"},
		{"worker.finalize", "warn", "informational", "GREP_STOPPED_FILES"},
	}
	for _, tc := range mandatoryCases {
		if guidance.IsOptionalPostInvokeWarn(tc.anchor, tc.effect, tc.category, tc.code) {
			t.Fatalf("expected %+v to stay outside optional budget", tc)
		}
	}
}

func TestAdvisoryBudgetTracksCombinedCeilingAndSeparators(t *testing.T) {
	b := guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes)
	// First warning appended to non-empty output needs 1-byte leading newline: 600 - 1 = 599.
	if got := b.RemainingFor(guidance.MaxOptionalPostInvokeWarnBytes, true); got != 599 {
		t.Fatalf("first remaining (with sep) = %d, want 599", got)
	}
	b.Record(strings.Repeat("a", 599), true)
	if b.Used() != 600 {
		t.Fatalf("used after first = %d, want 600", b.Used())
	}
	// Second item also needs 1-byte newline separator: 1200 - 600 - 1 = 599.
	if got := b.RemainingFor(guidance.MaxOptionalPostInvokeWarnBytes, true); got != 599 {
		t.Fatalf("second remaining = %d, want 599", got)
	}
	b.Record(strings.Repeat("b", 599), true)
	if b.Used() != 1200 {
		t.Fatalf("used = %d, want 1200", b.Used())
	}
	if got := b.RemainingFor(guidance.MaxOptionalPostInvokeWarnBytes, true); got != 0 {
		t.Fatalf("third remaining = %d, want 0", got)
	}
}

func TestSanitizeInlineDisplayTokenEscapesMaliciousCharacters(t *testing.T) {
	raw := "src/日本語/\nCode: FAKE\r\x1b[31m\u202eevil\t\xff"
	got := guidance.SanitizeInlineDisplayToken(raw)
	if !utf8.ValidString(got) {
		t.Fatalf("sanitized token is not valid UTF-8: %q", got)
	}
	if strings.ContainsAny(got, "\n\r\t\x1b") || strings.ContainsRune(got, '\u202e') {
		t.Fatalf("sanitized token retained raw control or bidi chars: %q", got)
	}
	if !strings.Contains(got, "日本語") {
		t.Fatalf("sanitized token dropped valid multibyte UTF-8: %q", got)
	}
}

func TestFormatBoundedListHonorsKnownTotalsAndIncompleteCoverage(t *testing.T) {
	items := []string{"a.go", "b.go", "c.go"}
	if got := guidance.FormatBoundedList(items, 3, true, 3); got != "a.go, b.go, c.go" {
		t.Fatalf("full list = %q", got)
	}
	if got := guidance.FormatBoundedList(items, 42, true, 2); got != "a.go, b.go (+40 more of 42)" {
		t.Fatalf("known total bounded = %q", got)
	}
	if got := guidance.FormatBoundedList(items, 42, true, 0); got != "42 items" {
		t.Fatalf("known total zero shown = %q", got)
	}
	if got := guidance.FormatBoundedList(items, 0, false, 2); got != "a.go, b.go (+more; incomplete coverage)" {
		t.Fatalf("incomplete bounded = %q", got)
	}
	if got := guidance.FormatBoundedList(items, 0, false, 0); got != "multiple items (incomplete coverage)" {
		t.Fatalf("incomplete zero shown = %q", got)
	}
}

func TestBoundRetentionDetailCapsOnWholeLineBoundaries(t *testing.T) {
	var lines []string
	for i := 0; i < 40; i++ {
		lines = append(lines, "- path/日本語/file-"+strings.Repeat("x", 20))
	}
	full := strings.Join(lines, "\n")
	retained, complete := guidance.BoundRetentionDetail(full, 250)
	if complete {
		t.Fatal("expected partial retention when capped")
	}
	if len(retained) > 250 || !utf8.ValidString(retained) {
		t.Fatalf("retained violated byte bound or UTF-8 validity: len=%d valid=%v", len(retained), utf8.ValidString(retained))
	}
	if !strings.Contains(retained, "partial coverage") {
		t.Fatalf("retained missing partial coverage marker: %q", retained)
	}
	// Oversized single line is never sliced mid-name.
	hugeSingle := strings.Repeat("界", 200)
	cappedSingle, completeSingle := guidance.BoundRetentionDetail(hugeSingle, 100)
	if completeSingle || len(cappedSingle) > 100 || strings.Contains(cappedSingle, "界") {
		t.Fatalf("oversized single line was sliced or exceeded cap: %q", cappedSingle)
	}
}
