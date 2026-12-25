package repomap

import (
	"context"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter/grammars"
)

func TestMarkdownDefinitionBlockMatrix(t *testing.T) {
	for _, tc := range []struct{ name, source, heading, span string }{
		{"slash", "### a/b\n", "a/b", "### a/b\n"},
		{"closing hashes", "## Closing ##\n", "Closing", "## Closing ##\n"},
		{"literal hash", "## C#\n", "C#", "## C#\n"},
		{"unicode CRLF", "# café 🐺\r\nbody\r\n", "café 🐺", "# café 🐺\r\n"},
		{"setext", "Guide\n=====\n\nBody\n", "Guide", "Guide\n=====\n"},
		{"multiline setext", "First line\nSecond line\n---\n\nBody\n", "First line\nSecond line", "First line\nSecond line\n---\n"},
		{"blockquote", "> ## Quoted\n", "Quoted", "> ## Quoted\n"},
		{"list", "- ## Listed\n", "Listed", "- ## Listed\n"},
		{"indented code", "    # Code\n\n## Actual\n", "Actual", "## Actual\n"},
		{"long fence", "````md\n```\n# Code\n````\n\n## Actual\n", "Actual", "## Actual\n"},
		{"HTML block", "<div>\n# Code\n</div>\n\n## Actual\n", "Actual", "## Actual\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := []byte(tc.source)
			spans, language, supported, err := DefinitionSpans(t.Context(), "markdown", "fixture.md", src)
			testutil.FailErr(t, "extract Markdown definitions", err)
			if language != "markdown" || !supported || len(spans) != 1 || spans[0].Name != tc.heading {
				t.Fatalf("definitions = %+v, language=%q supported=%v", spans, language, supported)
			}
			span := spans[0]
			if got := string(src[span.StartByte:span.EndByte]); got != tc.span {
				t.Fatalf("source span = %q want %q", got, tc.span)
			}
			row := strings.Count(tc.source[:span.StartByte], "\n")
			if span.StartRow != row || span.StartCol != 0 {
				t.Fatalf("source coordinates = %+v", span)
			}
		})
	}
}

func TestMarkdownDefinitionsHandleProseAndTables(t *testing.T) {
	src := []byte("# First\n\n" + strings.Repeat("A paragraph with a [reference](target.md), `inline code`, and ordinary prose.\n\n", 400) +
		"## Last\n\n| Field | Description |\n|---|---|\n" + strings.Repeat("| Value | A description with **emphasis**. |\n", 300))
	out := sourceTags(t.Context(), "guide.md", src)
	if out.Skip.ParseIncomplete != 0 || out.Skip.ParseFailed != 0 || len(out.Definitions) != 2 {
		t.Fatalf("Markdown outline incomplete: skip=%+v definitions=%+v", out.Skip, out.Definitions)
	}
	if out.Definitions[0].Name != "First" || out.Definitions[1].Name != "Last" || out.Definitions[1].StartRow != 802 {
		t.Fatalf("Markdown headings = %+v", out.Definitions)
	}
}

// endingContext ends when it has been asked a number of times.
type endingContext struct {
	context.Context
	asked, last int
}

func (c *endingContext) Err() error {
	c.asked++
	if c.asked > c.last {
		return context.Canceled
	}
	return nil
}

// A document is read no further when the time for it is over, wherever in a
// line or post-parse step that is, and what was read of it is never an answer.
func TestADocumentIsLeftWhenItsTimeIsOver(t *testing.T) {
	markdown := grammars.DetectLanguageByName("markdown")
	cases := []struct {
		name string
		src  string
	}{
		{"> ", "# first\n\n" + strings.Repeat("> ", 400)},
		{">", "# first\n\n" + strings.Repeat(">", 400)},
		{"- ", "# first\n\n" + strings.Repeat("- ", 400) + "x"},
		{"1. ", "# first\n\n" + strings.Repeat("1. ", 400)},
		{"> - ", "# first\n\n" + strings.Repeat("> - ", 400)},
		{"line", "# first\n\n" + strings.Repeat("line\n", 400)},
		{"blank", "# first\n\n" + strings.Repeat("\n", 400)},
		{"table", "# first\n\n| a | b |\n| - | - |\n" + strings.Repeat("| a | b |\n", 400)},
		{"heading", "# first\n\n" + strings.Repeat("# heading\n", 400)},
		{"fence", "# first\n\n" + strings.Repeat("```\n", 400)},
		{"link_def", "# first\n\n" + strings.Repeat("[a]: b\n", 400)},
		{"link_def_quote", "# first\n\n" + strings.Repeat("[a]: 'x\n", 400)},
		{"unclosed_label", "# first\n\n[\n" + strings.Repeat("line\n", 400)},
		{"unclosed_title", "# first\n\n[a]: b '\n" + strings.Repeat("line\n", 400)},
		{"indented", "# first\n\n" + strings.Repeat("    code\n", 400)},
	}
	for _, tc := range cases {
		src := []byte(tc.src)
		whole := &endingContext{Context: t.Context(), last: math.MaxInt}
		if got := defaultTaggerCache.tag(whole, *markdown, src); got.failure != nil || len(got.facts.Tags) == 0 {
			t.Fatalf("%s: %v, %d headings", tc.name, got.failure, len(got.facts.Tags))
		}
		if whole.asked < 400 {
			t.Errorf("%s: asked %d times whether to go on", tc.name, whole.asked)
		}
		stops := make([]int, 0, 80)
		for last := range 40 {
			stops = append(stops, last)
		}
		// Also stop across the middle and tail so paragraph transformers, closure
		// scans, and the heading loop are each interrupted in flight.
		for _, frac := range []int{2, 4, 8} {
			if mid := whole.asked / frac; mid >= 40 {
				stops = append(stops, mid)
			}
		}
		for back := 1; back <= 30 && whole.asked-back >= 40; back++ {
			stops = append(stops, whole.asked-back)
		}
		for _, last := range stops {
			ctx := &endingContext{Context: t.Context(), last: last}
			got := defaultTaggerCache.tag(ctx, *markdown, src)
			if got.failure == nil || got.failure.Reason != tsparse.ReasonCanceled || got.failure.Final() || len(got.facts.Tags) != 0 {
				t.Errorf("%s: ended after %d: %v, %d headings", tc.name, last, got.failure, len(got.facts.Tags))
			}
			if ctx.asked > last+20 {
				t.Errorf("%s: asked %d times more after the end (stop=%d, total=%d)", tc.name, ctx.asked-last, last, whole.asked)
			}
		}
	}
}

// Link reference definitions and tables are transformed in linear work, and
// neither produces a false setext heading on a following underline.
func TestMarkdownLinkDefinitionsAndTablesStayLinearAndExact(t *testing.T) {
	markdown := grammars.DetectLanguageByName("markdown")
	for _, tc := range []struct {
		name   string
		prefix string
		unit   string
	}{
		{"link_def", "", "[a]: b\n"},
		{"link_def_quote", "", "[a]: 'x\n"},
		{"unclosed_label", "[\n", "line\n"},
		{"unclosed_title", "[a]: b '\n", "line\n"},
		{"table", "| a | b |\n| - | - |\n", "| a | b |\n"},
	} {
		steps := func(n int) int {
			ctx := &endingContext{Context: t.Context(), last: math.MaxInt}
			got := defaultTaggerCache.tag(ctx, *markdown, []byte(tc.prefix+strings.Repeat(tc.unit, n)))
			if got.failure != nil {
				t.Fatalf("%s (%d): %v", tc.name, n, got.failure)
			}
			return ctx.asked
		}
		once, fourTimes := steps(400), steps(1600)
		if fourTimes > 5*once+40 {
			t.Errorf("%s: %d steps for 400 lines, %d for 1600 lines (superlinear)", tc.name, once, fourTimes)
		}
		// Large link-definition paragraphs must finish promptly (catches uncounted
		// quadratic inner loops such as scanning segments backward per definition).
		if tc.name == "link_def" || tc.name == "link_def_quote" {
			got := defaultTaggerCache.tag(t.Context(), *markdown, []byte(strings.Repeat(tc.unit, 20000)))
			if got.failure != nil {
				t.Fatalf("%s (20000): %v", tc.name, got.failure)
			}
		}
	}

	for _, tc := range []struct {
		name string
		src  string
		want []string
	}{
		{"link_def_before_underline", "[a]: b\n===\n", nil},
		{"link_def_then_setext", "[a]: b\nTitle\n===\n", []string{"Title"}},
		{"table_before_dash", "0\n-:\n-\n", nil},
		{"table_then_heading", "| h1 | h2 |\n| - | - |\n| a | b |\n\n## After\n", []string{"After"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spans, _, _, err := DefinitionSpans(t.Context(), "markdown", "fixture.md", []byte(tc.src))
			testutil.FailErr(t, "extract Markdown definitions", err)
			if len(spans) != len(tc.want) {
				t.Fatalf("headings = %+v, want %v", spans, tc.want)
			}
			for i, name := range tc.want {
				if spans[i].Name != name {
					t.Fatalf("heading[%d] = %q, want %q", i, spans[i].Name, name)
				}
			}
		})
	}
}

func FuzzMarkdownDefinitionRanges(f *testing.F) {
	for _, seed := range []string{"# Heading\n", "> ## café 🐺\r\n", "first\nsecond\n===\n", "````\n# hidden\n````\n", "\x00\xff\n# after bytes\n", "# \v", "# \f"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, source string) {
		if len(source) > 64*1024 {
			t.Skip("bounded Markdown fixture")
		}
		src := []byte(source)
		previousEnd := 0
		parsed := markdownTags(t.Context(), src)
		if parsed.failure != nil {
			testutil.FailErr(t, "parse bounded Markdown input", parsed.failure)
		}
		for _, tag := range parsed.facts.Tags {
			span, name := tag.Range, tag.NameRange
			if int(span.StartByte) < previousEnd || span.StartByte > span.EndByte || int(span.EndByte) > len(src) ||
				name.StartByte < span.StartByte || name.EndByte > span.EndByte || name.StartByte > name.EndByte {
				t.Fatalf("invalid Markdown source ranges: %+v", tag)
			}
			if tag.Kind != "definition.section" || strings.TrimSpace(tag.Name) == "" {
				t.Fatalf("invalid heading: %+v", tag)
			}
			if row := strings.Count(source[:span.StartByte], "\n"); int(span.StartPoint.Row) != row {
				t.Fatalf("heading line = %d want %d", span.StartPoint.Row, row)
			}
			previousEnd = int(span.EndByte)
		}
	})
}

func TestMarkdownSourceRangeBounds(t *testing.T) {
	for _, tc := range []struct {
		name             string
		lines            []int
		size, start, end int
		valid            bool
	}{
		{"empty source", []int{0}, 0, 0, 0, true},
		{"multiline", []int{0, 3}, 7, 2, 7, true},
		{"negative start", []int{0}, 7, -1, 4, false},
		{"reversed", []int{0}, 7, 5, 4, false},
		{"beyond source", []int{0}, 7, 0, 8, false},
		{"missing lines", nil, 7, 0, 4, false},
		{"missing first line", []int{3}, 7, 0, 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			span, valid := markdownSourceRange(tc.lines, tc.size, tc.start, tc.end)
			if valid != tc.valid {
				t.Fatalf("range validity=%v, want %v: %+v", valid, tc.valid, span)
			}
			if valid && (int(span.StartByte) != tc.start || int(span.EndByte) != tc.end) {
				t.Fatalf("byte coordinates changed: %+v", span)
			}
		})
	}
	if strconv.IntSize < 64 {
		return
	}
	maximum := int64(math.MaxUint32)
	limit := int(maximum)
	span, valid := markdownSourceRange([]int{0}, limit, limit, limit)
	if !valid || span.EndByte != math.MaxUint32 || span.EndPoint.Column != math.MaxUint32 {
		t.Fatalf("maximum representable coordinate lost: %+v, %v", span, valid)
	}
	if _, valid := markdownSourceRange([]int{0}, limit+1, 0, limit+1); valid {
		t.Fatal("accepted a byte offset that wraps uint32")
	}
}
