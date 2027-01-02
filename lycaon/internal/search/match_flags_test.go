package search

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDefaultSearchMatcherUsesCaseInsensitiveSubstring(t *testing.T) {
	m, err := compileSearchTermMatcher("Toolbar", false, MatchFlags{})
	testutil.FailErr(t, "compile search matcher", err)
	if !m.matches("the toolbar front") {
		t.Fatal("expected case-insensitive substring match")
	}
	if m.matches("tool") {
		t.Fatal("partial term should not match as whole needle when needle is Toolbar")
	}
}

func TestRegexMatcherCaseAndWord(t *testing.T) {
	m, err := compileReplaceMatcher(TextExpr{Text: `foo(\d+)`}, MatchFlags{Regex: true})
	testutil.FailErr(t, "compile replace matcher", err)
	if !m.matches("Foo42") {
		t.Fatal("expected FoldCase regex match")
	}
	line := "x Foo42 y"
	spans := m.findAll(line, "N$1")
	if len(spans) != 1 {
		t.Fatalf("spans = %v", spans)
	}
	frag := spans[0].fragment
	if frag != "N42" {
		t.Fatalf("expand = %q", frag)
	}

	wm, err := compileSearchTermMatcher("foo", false, MatchFlags{WholeWord: true, CaseSensitive: true})
	testutil.FailErr(t, "compile whole-word search matcher", err)
	if wm.matches("foobar") {
		t.Fatal("whole-word should reject foobar")
	}
	if !wm.matches("a foo b") {
		t.Fatal("whole-word should match foo")
	}
}

func TestInvalidRegexMatchError(t *testing.T) {
	_, err := compileSearchTermMatcher(`(`, false, MatchFlags{Regex: true})
	if err == nil {
		t.Fatal("expected error")
	}
	var me *MatchError
	if !errors.As(err, &me) {
		t.Fatalf("want MatchError, got %T", err)
	}
}

func TestCaseInsensitiveReplaceMatcherPreservesUnicodeByteRanges(t *testing.T) {
	m, err := compileReplaceMatcher(TextExpr{Text: "k"}, MatchFlags{})
	testutil.FailErr(t, "compile Unicode replace matcher", err)
	line := "a\u212ab"
	spans := m.findAll(line, "K")
	if len(spans) != 1 {
		t.Fatalf("spans = %v, want one Kelvin-sign match", spans)
	}
	if spans[0].start != 1 || spans[0].end != 1+len("\u212a") {
		t.Fatalf("span = [%d,%d), want [1,%d) for full UTF-8 Kelvin sign", spans[0].start, spans[0].end, 1+len("\u212a"))
	}
	if got := line[:spans[0].start] + spans[0].fragment + line[spans[0].end:]; got != "aKb" {
		t.Fatalf("spliced Unicode replacement = %q, want %q", got, "aKb")
	}

	asciiLine := "akb"
	asciiSpans := m.findAll(asciiLine, "K")
	if len(asciiSpans) != 1 {
		t.Fatalf("ascii spans = %v, want 1", asciiSpans)
	}
	if got := asciiLine[:asciiSpans[0].start] + asciiSpans[0].fragment + asciiLine[asciiSpans[0].end:]; got != "aKb" {
		t.Fatalf("spliced ASCII replacement = %q, want %q", got, "aKb")
	}
}
