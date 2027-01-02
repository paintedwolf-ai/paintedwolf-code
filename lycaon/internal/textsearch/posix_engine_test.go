package textsearch

import (
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPOSIXEngineFindsPositionedLongestMatchesWithSubexpressions(t *testing.T) {
	engine, err := NewPOSIXEngine()
	testutil.FailErr(t, "create POSIX regex engine", err)
	for _, c := range []struct {
		name     string
		pattern  string
		extended bool
		subject  string
		from     int
		want     []int
		groups   int
	}{
		{"subexpression rule prefers the earlier group longest", `(a|ab)(c|bcd)(d*)`, true, "abcd", 0, []int{0, 4, 0, 2, 2, 3, 3, 4}, 3},
		{"first group takes the longest share", `(a*)(a*)`, true, "aa", 0, []int{0, 2, 0, 2, 2, 2}, 2},
		{"alternation inside groups", `(ab|a)(bc|c)`, true, "abc", 0, []int{0, 3, 0, 2, 2, 3}, 2},
		{"BRE back reference", `\(a*\)\(b\)\1`, false, "xaabaa", 0, []int{1, 6, 1, 3, 3, 4}, 2},
		{"last iteration of a repeated group", `\(a\|b\)*`, false, "ab", 0, []int{0, 2, 1, 2}, 1},
		{"unset group", `(a)|b`, true, "b", 0, []int{0, 1, -1, -1}, 1},
		{"empty match is reported", `x*`, false, "abc", 0, []int{0, 0}, 0},
		{"empty match at the offset", `x*`, false, "abc", 2, []int{2, 2}, 0},
		{"positioned search", `ab`, false, "ab ab", 1, []int{3, 5}, 0},
		{"anchor sees the whole subject", `^ab`, false, "ab ab", 1, nil, 0},
		{"word start sees the previous byte", `\<b`, false, "ab b", 1, []int{3, 4}, 0},
		{"newline escape", `a\nb`, false, "a\nb", 0, []int{0, 3}, 0},
		{"dot matches newline", `a.b`, false, "a\nb", 0, []int{0, 3}, 0},
		{"negated class matches newline", `a[^x]b`, true, "a\nb", 0, []int{0, 3}, 0},
		{"byte offsets across scalars", `é+`, true, "aéé", 1, []int{1, 5}, 0},
		{"offset beyond the subject", `a`, false, "a", 2, nil, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			re, err := engine.Compile(t.Context(), c.pattern, c.extended)
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			got, err := re.Find(t.Context(), []byte(c.subject), c.from)
			if err != nil || !slices.Equal(got, c.want) || re.Groups() != c.groups {
				t.Fatalf("find %q in %q from %d = %v (%d groups), %v; want %v (%d)", c.pattern, c.subject, c.from, got, re.Groups(), err, c.want, c.groups)
			}
		})
	}
}

func TestPOSIXEngineFoldsCaseOnRequest(t *testing.T) {
	engine, err := NewPOSIXEngine()
	testutil.FailErr(t, "create POSIX regex engine", err)
	folded, err := engine.CompileFolded(t.Context(), `a[b-c]\(É\)`, false)
	testutil.FailErr(t, "compile case-folded POSIX pattern", err)
	if got, err := folded.Find(t.Context(), []byte("xACé"), 0); err != nil || !slices.Equal(got, []int{1, 5, 3, 5}) {
		t.Fatalf("folded find = %v, %v", got, err)
	}
	exact, err := engine.Compile(t.Context(), `a[b-c]`, false)
	testutil.FailErr(t, "compile POSIX pattern", err)
	if got, err := exact.Find(t.Context(), []byte("AC"), 0); err != nil || got != nil {
		t.Fatalf("exact find = %v, %v", got, err)
	}
}

func TestPOSIXEnginePreservesMarkersAdjacentToAlternation(t *testing.T) {
	engine, err := NewPOSIXEngine()
	testutil.FailErr(t, "create POSIX regex engine", err)
	for _, c := range []struct {
		name     string
		pattern  string
		extended bool
		folded   bool
		subject  string
		want     []int
	}{
		{"word boundary before bar with literal in group", `(\b|_)foo`, true, false, "foo", []int{0, 3, 0, 0}},
		{"word boundary after bar with literal in group", `(_|\b)foo`, true, false, "foo", []int{0, 3, 0, 0}},
		{"word boundary before bar with set", `(\b|[0-9])foo`, true, false, "foo", []int{0, 3, 0, 0}},
		{"word boundary after bar with set", `([0-9]|\b)foo`, true, false, "foo", []int{0, 3, 0, 0}},
		{"word boundary before bar with dot", `(\b|.)foo`, true, false, "foo", []int{0, 3, 0, 0}},
		{"word boundary after bar with dot", `(.|\b)foo`, true, false, "foo", []int{0, 3, 0, 0}},
		{"word boundary at top level before bar", `\b|x`, true, false, "foo", []int{0, 0}},
		{"word boundary at top level after bar", `x|\b`, true, false, "foo", []int{0, 0}},
		{"non-word boundary before bar", `(\B|_)foo`, true, false, "barfoo", []int{3, 6, 3, 3}},
		{"non-word boundary after bar", `(_|\B)foo`, true, false, "barfoo", []int{3, 6, 3, 3}},
		{"word start before bar", `(\<|_)foo`, true, false, "foo", []int{0, 3, 0, 0}},
		{"word start after bar", `(_|\<)foo`, true, false, "foo", []int{0, 3, 0, 0}},
		{"word end before bar", `foo(\>|_)`, true, false, "foo", []int{0, 3, 3, 3}},
		{"word end after bar", `foo(_|\>)`, true, false, "foo", []int{0, 3, 3, 3}},
		{"backref before bar with literal", `(a)(\1|b)`, true, false, "aa", []int{0, 2, 0, 1, 1, 2}},
		{"backref after bar with literal", `(a)(b|\1)`, true, false, "aa", []int{0, 2, 0, 1, 1, 2}},
		{"backref before bar with set", `(a)(\1|[0-9])`, true, false, "aa", []int{0, 2, 0, 1, 1, 2}},
		{"backref after bar with dot", `(a)(.|\1)`, true, false, "aa", []int{0, 2, 0, 1, 1, 2}},
		{"word boundary before bar folded", `(\b|_)foo`, true, true, "FOO", []int{0, 3, 0, 0}},
		{"backref before bar folded", `(a)(\1|b)`, true, true, "aA", []int{0, 2, 0, 1, 1, 2}},
		{"backref after bar folded", `(a)(b|\1)`, true, true, "aA", []int{0, 2, 0, 1, 1, 2}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var (
				re  PosixRegex
				err error
			)
			if c.folded {
				re, err = engine.CompileFolded(t.Context(), c.pattern, c.extended)
			} else {
				re, err = engine.Compile(t.Context(), c.pattern, c.extended)
			}
			testutil.FailErr(t, "compile POSIX pattern", err)
			got, err := re.Find(t.Context(), []byte(c.subject), 0)
			if err != nil || !slices.Equal(got, c.want) {
				t.Fatalf("find %q (folded=%v) in %q = %v, %v; want %v", c.pattern, c.folded, c.subject, got, err, c.want)
			}
		})
	}
}

func TestPOSIXEngineFoldedBackrefMatchesAllCaseForms(t *testing.T) {
	engine, err := NewPOSIXEngine()
	testutil.FailErr(t, "create POSIX regex engine", err)
	for _, c := range []struct {
		name    string
		pattern string
		folded  bool
		subject string
		want    []int
	}{
		{"Greek sigma final folded", `\(Σ\)\1`, true, "Σς", []int{0, 4, 0, 2}},
		{"Greek sigma medial folded", `\(Σ\)\1`, true, "Σσ", []int{0, 4, 0, 2}},
		{"Greek final sigma to upper folded", `\(ς\)\1`, true, "ςΣ", []int{0, 4, 0, 2}},
		{"Greek sigma mismatch folded", `\(Σ\)\1`, true, "Σα", nil},
		{"Greek sigma final exact does not match", `\(Σ\)\1`, false, "Σς", nil},
		{"Kelvin sign folded", `\(k\)\1`, true, "kK", []int{0, 4, 0, 1}},
		{"Long s folded", `\(s\)\1`, true, "sſ", []int{0, 3, 0, 1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var (
				re  PosixRegex
				err error
			)
			if c.folded {
				re, err = engine.CompileFolded(t.Context(), c.pattern, false)
			} else {
				re, err = engine.Compile(t.Context(), c.pattern, false)
			}
			testutil.FailErr(t, "compile POSIX pattern", err)
			got, err := re.Find(t.Context(), []byte(c.subject), 0)
			if err != nil || !slices.Equal(got, c.want) {
				t.Fatalf("find %q (folded=%v) in %q = %v, %v; want %v", c.pattern, c.folded, c.subject, got, err, c.want)
			}
		})
	}
}

// TestPOSIXEngineSubstitutesGlobally drives the engine the way s///g does:
// an empty match right after a previous match is skipped and the search
// advances one scalar.
func TestPOSIXEngineSubstitutesGlobally(t *testing.T) {
	engine, err := NewPOSIXEngine()
	testutil.FailErr(t, "create POSIX regex engine", err)
	re, err := engine.Compile(t.Context(), `x*`, false)
	testutil.FailErr(t, "compile POSIX pattern", err)
	subject := []byte("abxc")
	var out strings.Builder
	copied, previous := 0, -1
	for from := 0; from <= len(subject); {
		m, err := re.Find(t.Context(), subject, from)
		testutil.FailErr(t, "find next POSIX match", err)
		if m == nil {
			break
		}
		empty := m[0] == m[1]
		if empty && m[0] == previous {
			from = m[0] + 1
			continue
		}
		out.Write(subject[copied:m[0]])
		out.WriteString("-")
		copied, previous = m[1], m[1]
		from = m[1]
		if m[0] == m[1] {
			from++
		}
	}
	out.Write(subject[copied:])
	if got := out.String(); got != "-a-b-c-" {
		t.Fatalf("s/x*/-/g = %q", got)
	}
}

func TestPOSIXEngineRefusesAndMeters(t *testing.T) {
	engine, err := NewPOSIXEngine()
	testutil.FailErr(t, "create POSIX regex engine", err)
	var pattern *PatternError
	if _, err := engine.Compile(t.Context(), `\(`, false); !errors.As(err, &pattern) || pattern.Code.String() != policycode.GrepRegexInvalid.String() {
		t.Fatalf("invalid: %v", err)
	}
	if _, err := engine.Compile(t.Context(), `\d`, false); !errors.As(err, &pattern) || pattern.Code.String() != policycode.GrepRegexUnsupported.String() {
		t.Fatalf("unsupported: %v", err)
	}
	if _, err := engine.Compile(t.Context(), strings.Repeat("a", int(engine.Limits.PatternBytes)+1), true); budgetResource(t, err) != "regex_pattern_bytes" {
		t.Fatalf("pattern bytes: %v", err)
	}
	re, err := engine.Compile(t.Context(), `\(a*\)*\1b`, false)
	testutil.FailErr(t, "engine.Compile failed", err)
	if _, err := re.Find(t.Context(), []byte(strings.Repeat("a", 40)), 0); budgetResource(t, err) != "regex_work_steps" {
		t.Fatalf("catastrophic: %v", err)
	}
	small := engine
	small.Limits.InputBytes = 2
	re, err = small.Compile(t.Context(), `a`, false)
	testutil.FailErr(t, "compile input-bounded POSIX pattern", err)
	if _, err := re.Find(t.Context(), []byte("aaa"), 0); budgetResource(t, err) != "regex_input_bytes" {
		t.Fatalf("input bytes: %v", err)
	}
}

func TestNamedClassesMatchStandardPOSIXASCII(t *testing.T) {
	engine, err := NewPOSIXEngine()
	testutil.FailErr(t, "create POSIX regex engine", err)
	if len(posixClasses) == 0 {
		t.Fatal("posixClasses is empty")
	}
	for _, name := range slices.Sorted(maps.Keys(posixClasses)) {
		t.Run(name, func(t *testing.T) {
			member, ok := POSIXClass(name)
			if !ok || member == nil {
				t.Fatalf("POSIXClass(%q) returned ok=%v, nil=%v; want valid predicate", name, ok, member == nil)
			}
			expr := "[[:" + name + ":]]"
			re, err := engine.Compile(t.Context(), expr, true)
			testutil.FailErr(t, "compile POSIX class "+name, err)
			stdRe := regexp.MustCompile(expr)
			for i := range 128 {
				buf := []byte{byte(i)}
				want := stdRe.Match(buf)
				match, err := re.Find(t.Context(), buf, 0)
				testutil.FailErr(t, "find POSIX class "+name, err)
				if got := len(match) > 0; got != want {
					t.Errorf("class %s, byte 0x%02x: engine match=%v, stdlib regexp=%v", name, i, got, want)
				}
				if got := member(byte(i)); got != want {
					t.Errorf("class %s, byte 0x%02x: POSIXClass=%v, stdlib regexp=%v", name, i, got, want)
				}
			}
		})
	}
	if member, ok := POSIXClass("unknown"); ok || member != nil {
		t.Fatalf("POSIXClass(unknown) returned ok=%v, nil=%v; want false, true", ok, member == nil)
	}
	var pattern *PatternError
	if _, err := engine.Compile(t.Context(), "[[:unknown:]]", true); !errors.As(err, &pattern) || pattern.Code != policycode.GrepRegexInvalid {
		t.Fatalf("compile unknown POSIX class = %v, want %s", err, policycode.GrepRegexInvalid)
	}
}
