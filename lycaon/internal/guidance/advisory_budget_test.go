package guidance_test

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Over every anchor, effect, declared category and emit channel, only
// informational or advisory tool.post_invoke warnings and source notes join the
// optional budget, and each optional warning gets its class's ceiling.
func TestOptionalPostInvokeClassificationOverEveryAnchorEffectAndCategory(t *testing.T) {
	anchors := []string{"tool.post_invoke", "tool.pre_invoke", "worker.finalize", "credential.assignment"}
	effects := []string{"warn", "block", "nudge"}
	categories := []string{"informational", "Advisory", "recoverable", "control-plane", "expected_behavior", "", "unknown"}
	for _, emit := range []string{guidance.SourceNavigationNoteEmit, " " + guidance.SourceNavigationNoteEmit + " ", "guard:grep_stopped_files", "guard:sandbox", ""} {
		note := guidance.IsSourceNavigationNoteEmit(emit)
		wantCeiling := guidance.MaxOptionalPostInvokeWarnBytes
		if note {
			wantCeiling = guidance.MaxSourceNavigationNoteBytes
		}
		if got := guidance.OptionalPostInvokeCeiling(emit); got != wantCeiling {
			t.Fatalf("ceiling(%q) = %d, want %d", emit, got, wantCeiling)
		}
		for _, anchor := range anchors {
			for _, effect := range effects {
				for _, category := range categories {
					lower := strings.ToLower(category)
					want := anchor == "tool.post_invoke" && effect == "warn" && (note || lower == "informational" || lower == "advisory")
					if got := guidance.IsOptionalPostInvokeWarn(anchor, effect, category, emit); got != want {
						t.Fatalf("IsOptionalPostInvokeWarn(%q, %q, %q, %q) = %t, want %t", anchor, effect, category, emit, got, want)
					}
				}
			}
		}
	}
}

// Over every sequence of up to three warnings, each sized around the per-item
// and combined ceilings, with and without separators, the budget never offers
// more than the item ceiling or the combined limit, offers less than the item
// ceiling only when it then fills the limit exactly, and charges exactly what
// was recorded.
func TestAdvisoryBudgetOverWarningSequencesAroundCeilings(t *testing.T) {
	sizes := []int{0, 1, 239, 240, 241, 598, 599, 600, 601, 1199, 1200}
	itemCaps := []int{guidance.MaxOptionalPostInvokeWarnBytes, guidance.MaxSourceNavigationNoteBytes}
	type step struct {
		size, itemCap int
		sep           bool
	}
	var steps []step
	for _, size := range sizes {
		for _, itemCap := range itemCaps {
			for _, sep := range []bool{false, true} {
				steps = append(steps, step{size, itemCap, sep})
			}
		}
	}
	var walk func(b *guidance.AdvisoryBudget, depth int, trail []step)
	walk = func(b *guidance.AdvisoryBudget, depth int, trail []step) {
		if depth == 3 {
			return
		}
		for _, st := range steps {
			used := b.Used()
			sepBytes := 0
			if st.sep {
				sepBytes = 1
			}
			next := *b
			remaining := next.RemainingFor(st.itemCap, st.sep)
			if remaining < 0 || remaining > st.itemCap-sepBytes || (remaining > 0 && used+sepBytes+remaining > next.Limit()) {
				t.Fatalf("after %v: RemainingFor(%d, %t) = %d with %d of %d used", trail, st.itemCap, st.sep, remaining, used, next.Limit())
			}
			if remaining < st.itemCap-sepBytes && remaining > 0 && used+sepBytes+remaining != next.Limit() {
				t.Fatalf("after %v: offered %d below the item ceiling without filling the limit", trail, remaining)
			}
			body := strings.Repeat("a", min(st.size, remaining))
			count := next.Count()
			next.Record(body, st.sep)
			wantUsed, wantCount := used, count
			if body != "" {
				wantUsed += sepBytes + len(body)
				wantCount++
			}
			if next.Used() != wantUsed || next.Count() != wantCount || next.Used() > next.Limit() {
				t.Fatalf("after %v + %+v: used %d count %d, want %d and %d within %d", trail, st, next.Used(), next.Count(), wantUsed, wantCount, next.Limit())
			}
			walk(&next, depth+1, append(slices.Clip(trail), st))
		}
	}
	walk(guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes), 0, nil)
}

// Every rune of each Unicode class that can break or hide inline framing is
// escaped to ASCII, ordinary printable text and invalid bytes stay
// distinguishable, the result is valid UTF-8, and sanitizing twice changes
// nothing.
func TestSanitizeInlineDisplayTokenOverCharacterClasses(t *testing.T) {
	var unsafeRunes []rune
	for r := rune(0); r <= 0x9f; r++ {
		if unicode.IsControl(r) {
			unsafeRunes = append(unsafeRunes, r)
		}
	}
	for _, table := range []*unicode.RangeTable{unicode.Cf, unicode.Zl, unicode.Zp} {
		for _, r16 := range table.R16 {
			for r := rune(r16.Lo); r <= rune(r16.Hi); r += rune(r16.Stride) {
				unsafeRunes = append(unsafeRunes, r)
			}
		}
		for _, r32 := range table.R32 {
			for r := rune(r32.Lo); r <= rune(r32.Hi); r += rune(r32.Stride) {
				unsafeRunes = append(unsafeRunes, r)
			}
		}
	}
	printable := []string{"plain.go", "src/日本語/ファイル", "e\u0301", "🚀 launch", "ascii ~!@#$%^&*()"}
	for _, r := range unsafeRunes {
		for _, around := range printable {
			raw := around + string(r) + around
			got := guidance.SanitizeInlineDisplayToken(raw)
			if !utf8.ValidString(got) || strings.ContainsRune(got, r) {
				t.Fatalf("U+%04X kept raw in %q", r, got)
			}
			if !strings.HasPrefix(got, around) || !strings.HasSuffix(got, around) {
				t.Fatalf("U+%04X disturbed surrounding text: %q", r, got)
			}
			if again := guidance.SanitizeInlineDisplayToken(got); again != got {
				t.Fatalf("U+%04X: sanitizing twice changed %q to %q", r, got, again)
			}
		}
	}
	for _, text := range printable {
		if got := guidance.SanitizeInlineDisplayToken(text); got != text {
			t.Fatalf("printable %q became %q", text, got)
		}
	}
	for b := 0x80; b <= 0xff; b++ {
		raw := "a" + string([]byte{byte(b)}) + "b"
		if utf8.ValidString(raw) {
			continue
		}
		got := guidance.SanitizeInlineDisplayToken(raw)
		if !utf8.ValidString(got) || got != fmt.Sprintf(`a\x%02xb`, b) {
			t.Fatalf("invalid byte %#x sanitized to %q", b, got)
		}
	}
}

// Over every number of names shown, known totals and completeness, the list
// shows exactly the leading names and counts the rest only when the count is known.
func TestAdvisoryItemsShowLeadingNamesAndKnownCounts(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	names := []string{"a.go", "b.go", "c.go"}
	for _, total := range []int{0, 3, 42} {
		for _, complete := range []bool{false, true} {
			for shown := 0; shown <= len(names)+1; shown++ {
				label := fmt.Sprintf("total %d complete %t shown %d", total, complete, shown)
				got, err := guidance.RenderAdvisoryItems(t.Context(), "Summary", guidance.AdvisoryItems{Names: names, Total: total, Complete: complete}, shown)
				testutil.FailErr(t, label, err)
				for i, name := range names {
					if strings.Contains(got, name) != (i < shown) {
						t.Fatalf("%s: %q", label, got)
					}
				}
				known := max(total, len(names))
				if strings.Contains(got, strconv.Itoa(known)) != (complete && min(shown, len(names)) < known) {
					t.Fatalf("%s: count of %d in %q", label, known, got)
				}
			}
		}
	}
}

// Over line counts, line lengths, rune widths and caps, retained detail is the
// whole text when it fits and otherwise the longest run of whole leading lines
// within the cap: no line or rune is ever cut.
func TestBoundRetentionDetailOverLineShapesAndCaps(t *testing.T) {
	widths := []string{"x", "é", "界", "🚀"}
	for _, width := range widths {
		for _, runesPerLine := range []int{0, 1, 7, 40, 200} {
			for _, lineCount := range []int{1, 2, 3, 40} {
				lines := make([]string, lineCount)
				for i := range lines {
					lines[i] = fmt.Sprintf("L%02d:", i) + strings.Repeat(width, runesPerLine)
				}
				full := strings.Join(lines, "\n")
				for _, maxBytes := range []int{0, 1, 10, 49, 50, 51, 60, 100, 250, 1000, len(full) - 1, len(full)} {
					retained, complete := guidance.BoundRetentionDetail(full, maxBytes)
					label := fmt.Sprintf("%q×%d×%d cap %d", width, runesPerLine, lineCount, maxBytes)
					if maxBytes <= 0 || len(full) <= maxBytes {
						if !complete || retained != full {
							t.Fatalf("%s: fitting text changed (complete=%t)", label, complete)
						}
						continue
					}
					if complete || len(retained) > maxBytes || !utf8.ValidString(retained) {
						t.Fatalf("%s: complete=%t len=%d valid=%t", label, complete, len(retained), utf8.ValidString(retained))
					}
					kept := 0
					if retained != "" {
						kept = strings.Count(retained, "\n") + 1
					}
					if retained != strings.Join(lines[:kept], "\n") {
						t.Fatalf("%s: retained cuts a line: %q", label, retained)
					}
					if len(strings.Join(lines[:kept+1], "\n")) <= maxBytes {
						t.Fatalf("%s: kept %d lines though %d fit", label, kept, kept+1)
					}
				}
			}
		}
	}
}
