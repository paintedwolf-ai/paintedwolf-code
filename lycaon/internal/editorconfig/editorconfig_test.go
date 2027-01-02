package editorconfig

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestParseReadsRootAndSections(t *testing.T) {
	f := Parse("", "\nroot = true\n\n[*]\nindent_style = space\nindent_size = 2\n\n[*.go]\r\nINDENT_STYLE = tab\n; comment\n# comment\n")
	if !f.Root {
		t.Fatal("root = true in the preamble should mark the file as root")
	}
	if len(f.Sections) != 3 || *f.Sections[1].Pattern != "*" || f.Sections[2].Pairs["indent_style"] != "tab" {
		t.Fatalf("sections = %+v", f.Sections)
	}
}

func TestMatchPattern(t *testing.T) {
	cases := []struct {
		pattern, rel string
		want         bool
	}{
		{"*.ts", "src/foo.ts", true},
		{"*.ts", "src/foo.js", false},
		{"lib/**.js", "lib/a/b.js", true},
		{"**/vendor/*.go", "vendor/x.go", true},
		{"**/vendor/*.go", "a/vendor/x.go", true},
		{"{package.json,.travis.yml}", "package.json", true},
		{"file{1..3}.txt", "file2.txt", true},
		{"file{1..3}.txt", "file4.txt", false},
		{"/vendor.go", "vendor.go", true},
		{"/vendor.go", "a/vendor.go", false},
		{"/*.ts", "a/foo.ts", false},
		{"{s1}", "{s1}", true},
		{"{s1}", "s1", false},
		{`foo\*.txt`, "foo*.txt", true},
		{`foo\*.txt`, "foobar.txt", false},
		{"[!a]b.c", "xb.c", true},
		{"[!a]b.c", "ab.c", false},
		{"[a-]x", "-x", true},
		{"[a-]x", "bx", false},
		{"?.md", "a/b.md", true},
		{"a?b", "a/b", false},
	}
	for _, tc := range cases {
		if got := MatchPattern(tc.pattern, tc.rel); got != tc.want {
			t.Errorf("MatchPattern(%q, %q) = %v, want %v", tc.pattern, tc.rel, got, tc.want)
		}
	}
}

func TestResolveNearerConfigWinsAndUnsetClears(t *testing.T) {
	root := Parse("", "[*]\nindent_style = space\nindent_size = 2\ntrim_trailing_whitespace = true\ninsert_final_newline = true\n")
	nested := Parse("lycaon", "[*.go]\nindent_style = tab\nindent_size = 4\ninsert_final_newline = unset\n")
	got, _ := resolveContributors("lycaon/main.go", []File{root, nested})
	if got.IndentStyle != IndentTab || got.IndentSize != 4 || got.TrimTrailingWhitespace == nil || !*got.TrimTrailingWhitespace || got.InsertFinalNewline != nil {
		t.Fatalf("Resolve = %+v", got)
	}
	if other, _ := resolveContributors("docs/a.md", []File{root, nested}); other.IndentStyle != IndentSpace || other.IndentSize != 2 {
		t.Fatalf("a file outside the nested section should keep the root pairs, got %+v", other)
	}
}

func TestMergeIgnoresUnrecognizedValues(t *testing.T) {
	got := Properties{}.merge(map[string]string{
		"indent_style": "space", "indent_size": "tab", "tab_width": "0",
		"end_of_line": "cr", "trim_trailing_whitespace": "maybe", "charset": "ebcdic",
	})
	want := Properties{IndentStyle: IndentSpace, IndentSizeTab: true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("merge = %+v, want %+v", got, want)
	}
}

func TestIndentWidth(t *testing.T) {
	cases := []struct {
		props Properties
		want  int
	}{
		{Properties{}, 0},
		{Properties{TabWidth: 8}, 0},
		{Properties{IndentStyle: IndentSpace}, 4},
		{Properties{IndentStyle: IndentSpace, IndentSize: 2}, 2},
		{Properties{IndentStyle: IndentTab, TabWidth: 8}, 8},
		{Properties{IndentSizeTab: true, TabWidth: 3}, 3},
		{Properties{IndentSize: 2}, 2},
	}
	for _, tc := range cases {
		if got := tc.props.IndentWidth(); got != tc.want {
			t.Errorf("%+v.IndentWidth() = %d, want %d", tc.props, got, tc.want)
		}
	}
}

func TestSearchDirs(t *testing.T) {
	if got := SearchDirs("a/b/c.ts"); !reflect.DeepEqual(got, []string{"a/b", "a", ""}) {
		t.Fatalf("SearchDirs = %q", got)
	}
	if got := SearchDirs("c.ts"); !reflect.DeepEqual(got, []string{""}) {
		t.Fatalf("SearchDirs root file = %q", got)
	}
}

func TestLoadStopsAtRootTrue(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			testutil.FailErr(t, "mkdir", err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			testutil.FailErr(t, "write config", err)
		}
	}
	write(".editorconfig", "[*]\ntrim_trailing_whitespace = true\nend_of_line = crlf\n")
	write("pkg/.editorconfig", "root = true\n[*.py]\nindent_style = space\n")
	write("pkg/sub/x.py", "")

	got, err := Load(dir, "pkg/sub/x.py")
	if err != nil {
		testutil.FailErr(t, "load", err)
	}
	if got.IndentStyle != IndentSpace || got.TrimTrailingWhitespace != nil || got.EndOfLine != "" {
		t.Fatalf("root = true in pkg should hide the project config, got %+v", got)
	}
	outside, err := Load(dir, "x.py")
	if err != nil {
		testutil.FailErr(t, "load root file", err)
	}
	if outside.EndOfLine != EndOfLineCRLF {
		t.Fatalf("root file should read the project config, got %+v", outside)
	}
	none, err := Load(dir, "missing/dir/y.py")
	if err != nil {
		testutil.FailErr(t, "load under missing dir", err)
	}
	if none.EndOfLine != EndOfLineCRLF {
		t.Fatalf("a missing directory should fall through to the project config, got %+v", none)
	}
}

func TestLoadRefusesOversizedConfig(t *testing.T) {
	dir := t.TempDir()
	body := make([]byte, MaxFileBytes+1)
	if err := os.WriteFile(filepath.Join(dir, FileName), body, 0o644); err != nil {
		testutil.FailErr(t, "write config", err)
	}
	if _, err := Load(dir, "a.go"); err == nil {
		t.Fatal("an oversized config should fail to load")
	}
}

func TestKotlinLineLengthFallbackAndToggle(t *testing.T) {
	crossSection := Parse("", "[*]\nmax_line_length = 100\n[*.kts]\nij_kotlin_max_line_length = 140\n")
	if got, _ := resolveContributors("build.gradle.kts", []File{crossSection}); got.MaxLineLength != 100 {
		t.Fatalf("earlier max_line_length should beat later ij_kotlin_max_line_length, got %d", got.MaxLineLength)
	}
	maxOff := Parse("", "[*]\nmax_line_length = off\n[*.kt]\nij_kotlin_max_line_length = 120\n")
	if got, _ := resolveContributors("src/Main.kt", []File{maxOff}); got.MaxLineLength != 0 {
		t.Fatalf("max_line_length = off should stay 0 over Kotlin fallback, got %d", got.MaxLineLength)
	}
	unsetFallback := Parse("", "[*]\nmax_line_length = 100\n[*.kt]\nmax_line_length = unset\nij_kotlin_max_line_length = 120\n")
	if got, _ := resolveContributors("src/Main.kt", []File{unsetFallback}); got.MaxLineLength != 120 {
		t.Fatalf("max_line_length = unset should expose Kotlin fallback 120, got %d", got.MaxLineLength)
	}
	onlyKotlin := Parse("", "[*]\nij_kotlin_max_line_length = 120\n[*.kts]\nij_kotlin_max_line_length = off\n")
	if got, _ := resolveContributors("src/Main.kt", []File{onlyKotlin}); got.MaxLineLength != 120 {
		t.Fatalf("expected Kotlin fallback 120, got %d", got.MaxLineLength)
	}
	if got, _ := resolveContributors("build.gradle.kts", []File{onlyKotlin}); got.MaxLineLength != 0 {
		t.Fatalf("ij_kotlin_max_line_length = off should clear fallback, got %d", got.MaxLineLength)
	}
	if got, _ := resolveContributors("src/Main.java", []File{onlyKotlin}); got.MaxLineLength != 0 {
		t.Fatalf("non-Kotlin file should ignore Kotlin fallback, got %d", got.MaxLineLength)
	}
	ktlintDisabled := Parse("", "[*]\nmax_line_length = 100\n[*.kts]\nktlint_standard_max-line-length = disabled\n")
	if got, _ := resolveContributors("build.gradle.kts", []File{ktlintDisabled}); got.MaxLineLength != 0 {
		t.Fatalf("ktlint_standard_max-line-length = disabled should clear width, got %d", got.MaxLineLength)
	}
	if got, _ := resolveContributors("src/Main.kt", []File{ktlintDisabled}); got.MaxLineLength != 100 {
		t.Fatalf("enabled section should keep 100, got %d", got.MaxLineLength)
	}
	ktlintReenabled := Parse("", "[*]\nmax_line_length = 100\nktlint_standard_max-line-length = disabled\n[*.kt]\nktlint_standard_max-line-length = enabled\n")
	if got, _ := resolveContributors("src/Main.kt", []File{ktlintReenabled}); got.MaxLineLength != 100 {
		t.Fatalf("reenabled ktlint rule should restore 100, got %d", got.MaxLineLength)
	}
	bogusNumericToggle := Parse("", "[*.kt]\nktlint_standard_max-line-length = 140\n")
	if got, _ := resolveContributors("src/Main.kt", []File{bogusNumericToggle}); got.MaxLineLength != 0 {
		t.Fatalf("rule toggle should ignore numeric value, got %d", got.MaxLineLength)
	}
}

func TestMatchPatternBraceNumericRangeBounds(t *testing.T) {
	matchBounded := func(t *testing.T, pattern, rel string) bool {
		t.Helper()
		done := make(chan bool, 1)
		go func() {
			done <- MatchPattern(pattern, rel)
		}()
		select {
		case got := <-done:
			return got
		case <-time.After(2 * time.Second):
			t.Fatalf("MatchPattern(%q, %q) timed out", pattern, rel)
			return false
		}
	}

	fullSpanInner := fmt.Sprintf("%d..%d", math.MinInt, math.MaxInt)
	fullSpan := "{" + fullSpanInner + "}"
	if matchBounded(t, fullSpan, "0") {
		t.Fatalf("MatchPattern(%q, \"0\") = true, want false for overflowing range", fullSpan)
	}
	if !matchBounded(t, fullSpan, fullSpanInner) {
		t.Fatalf("MatchPattern(%q, %q) = false, want literal match for unexpanded range", fullSpan, fullSpanInner)
	}

	highRange := fmt.Sprintf("f{%d..%d}.txt", math.MaxInt-2, math.MaxInt)
	if !matchBounded(t, highRange, "f"+strconv.Itoa(math.MaxInt)+".txt") {
		t.Fatalf("MatchPattern(%q) failed to match math.MaxInt", highRange)
	}
	if !matchBounded(t, highRange, "f"+strconv.Itoa(math.MaxInt-2)+".txt") {
		t.Fatalf("MatchPattern(%q) failed to match math.MaxInt-2", highRange)
	}
	if matchBounded(t, highRange, "f"+strconv.Itoa(math.MaxInt-3)+".txt") {
		t.Fatalf("MatchPattern(%q) unexpectedly matched math.MaxInt-3", highRange)
	}

	lowRange := fmt.Sprintf("f{%d..%d}.txt", math.MinInt, math.MinInt+2)
	if !matchBounded(t, lowRange, "f"+strconv.Itoa(math.MinInt)+".txt") {
		t.Fatalf("MatchPattern(%q) failed to match math.MinInt", lowRange)
	}
	if !matchBounded(t, lowRange, "f"+strconv.Itoa(math.MinInt+2)+".txt") {
		t.Fatalf("MatchPattern(%q) failed to match math.MinInt+2", lowRange)
	}

	overLimitInner := fmt.Sprintf("0..%d", maxBraceRange+1)
	overLimit := "{" + overLimitInner + "}"
	if matchBounded(t, overLimit, "5") {
		t.Fatalf("MatchPattern(%q, \"5\") = true, want false over maxBraceRange", overLimit)
	}
	if !matchBounded(t, overLimit, overLimitInner) {
		t.Fatalf("MatchPattern(%q, %q) = false, want literal match over maxBraceRange", overLimit, overLimitInner)
	}

	if !matchBounded(t, "file{1..3}.txt", "file2.txt") {
		t.Fatal("MatchPattern(file{1..3}.txt, file2.txt) = false, want true")
	}
	if matchBounded(t, "file{1..3}.txt", "file4.txt") {
		t.Fatal("MatchPattern(file{1..3}.txt, file4.txt) = true, want false")
	}
}
