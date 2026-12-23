package textsearch

import (
	"errors"
	"strings"
	"testing"
)

func TestPatternRejections(t *testing.T) {
	limits := catalogLimits(t)
	for _, c := range []struct {
		dialect Dialect
		pattern string
		code    string
	}{
		{Basic, `\(a`, string(PatternErrorInvalid)},
		{Basic, `a\)`, string(PatternErrorInvalid)},
		{Basic, `a\{1`, string(PatternErrorInvalid)},
		{Basic, `a\{2,1\}`, string(PatternErrorInvalid)},
		{Basic, `\1\(a\)`, string(PatternErrorInvalid)},
		{Basic, `\(a\1\)`, string(PatternErrorInvalid)},
		{Basic, `[a`, string(PatternErrorInvalid)},
		{Basic, `[[:nope:]]`, string(PatternErrorInvalid)},
		{Basic, `a\`, string(PatternErrorInvalid)},
		{Basic, `\d`, string(PatternErrorUnsupported)},
		{Basic, `a\{1001\}`, string(PatternErrorUnsupported)},
		{Basic, "\U0010FF01", string(PatternErrorUnsupported)},
		{Extended, `(a`, string(PatternErrorInvalid)},
		{Extended, `a)`, string(PatternErrorInvalid)},
		{Extended, `a{3,2}`, string(PatternErrorInvalid)},
		{Extended, `\n`, string(PatternErrorUnsupported)},
		{Perl, `(?R)`, string(PatternErrorUnsupported)},
		{Perl, `(?<=a+)b`, string(PatternErrorUnsupported)},
		{Perl, `[`, string(PatternErrorInvalid)},
		{Perl, `(?<name>a)`, string(PatternErrorUnsupported)},
		{Perl, `(?P<name>a)`, string(PatternErrorUnsupported)},
		{Perl, `(?i)a`, string(PatternErrorUnsupported)},
		{Perl, `(?>a)`, string(PatternErrorUnsupported)},
		{Perl, `(?(1)a|b)`, string(PatternErrorUnsupported)},
		{Perl, `(?C1)`, string(PatternErrorUnsupported)},
		{Perl, `(*FAIL)`, string(PatternErrorUnsupported)},
		{Perl, `a*+`, string(PatternErrorUnsupported)},
		{Perl, `\p{L}`, string(PatternErrorUnsupported)},
		{Perl, `\R`, string(PatternErrorUnsupported)},
		{Perl, `\1(a)`, string(PatternErrorUnsupported)},
		{Perl, `(a\1)`, string(PatternErrorUnsupported)},
		{Perl, `\2(a)`, string(PatternErrorInvalid)},
		{Perl, `a{2,1}`, string(PatternErrorInvalid)},
		{Perl, `a{,2}`, string(PatternErrorUnsupported)},
		{Perl, `a**`, string(PatternErrorInvalid)},
		{Perl, `*a`, string(PatternErrorInvalid)},
		{Perl, `(?<=a(?:b|cd))x`, string(PatternErrorUnsupported)},
		{Perl, `(?=a)*`, string(PatternErrorUnsupported)},
		{Perl, `a)`, string(PatternErrorInvalid)},
		{Basic, `a\{1,x\}`, string(PatternErrorInvalid)},
		{Basic, `a\{40000\}`, string(PatternErrorInvalid)},
		{Basic, `a\{2\}*`, string(PatternErrorUnsupported)},
		{Basic, `a*\{2\}`, string(PatternErrorUnsupported)},
		{Basic, `a\}`, string(PatternErrorInvalid)},
		{Basic, `\{1\}`, string(PatternErrorInvalid)},
		{Basic, "[\U0010FF01]", string(PatternErrorUnsupported)},
		{Basic, `[[:alpha:]`, string(PatternErrorInvalid)},
		{Basic, `[[:alpha`, string(PatternErrorInvalid)},
		{Extended, "\\\U0010FF01", string(PatternErrorUnsupported)},
		{Extended, `a{2}{3}`, string(PatternErrorUnsupported)},
		{Perl, `\x{110000}`, string(PatternErrorInvalid)},
		{Perl, `\x{41`, string(PatternErrorInvalid)},
		{Perl, `\xZ`, string(PatternErrorInvalid)},
		{Perl, `[\D]`, string(PatternErrorUnsupported)},
		{Perl, `[\q]`, string(PatternErrorUnsupported)},
		{Perl, `[[:nope:]]`, string(PatternErrorInvalid)},
		{Perl, `[a-\d]`, string(PatternErrorInvalid)},
		{Perl, `[a-[:digit:]]`, string(PatternErrorInvalid)},
		{Perl, `[a`, string(PatternErrorInvalid)},
		{Perl, `[a\`, string(PatternErrorInvalid)},
		{Perl, `(a)\12`, string(PatternErrorUnsupported)},
		{Perl, `(a)(?<=\1)`, string(PatternErrorUnsupported)},
		{Perl, `(?#comment)`, string(PatternErrorUnsupported)},
		{Perl, `(a`, string(PatternErrorInvalid)},
		{Perl, "a\xff", string(PatternErrorInvalid)},
		{Perl, "[\xff]", string(PatternErrorInvalid)},
		{Perl, `a\`, string(PatternErrorInvalid)},
		{Perl, `a{1001}`, string(PatternErrorUnsupported)},
		{Perl, `a?+`, string(PatternErrorUnsupported)},
		{Perl, `a{2}{3}`, string(PatternErrorInvalid)},
		{Perl, `{2}`, string(PatternErrorInvalid)},
		{Fixed, "\xff", ""},
		{RE2, `a(b`, string(PatternErrorInvalid)},
		{RE2, `(a)\1`, string(PatternErrorInvalid)},
		{RE2, `(?<=a)b`, string(PatternErrorInvalid)},
	} {
		t.Run(string(c.dialect)+" "+c.pattern, func(t *testing.T) {
			if c.code == "" {
				// Fixed strings are exact bytes until -i or -w makes them a pattern.
				if _, err := Compile(t.Context(), Spec{Patterns: []string{c.pattern}, Dialect: c.dialect}, limits); err != nil {
					t.Fatalf("exact bytes: %v", err)
				}
				_, err := Compile(t.Context(), Spec{Patterns: []string{c.pattern}, Dialect: c.dialect, IgnoreCase: true}, limits)
				var pattern *PatternError
				if !errors.As(err, &pattern) || string(pattern.Kind) != string(PatternErrorUnsupported) || !strings.Contains(err.Error(), string(PatternErrorUnsupported)) {
					t.Fatalf("folded invalid UTF-8: %v", err)
				}
				return
			}
			_, err := Compile(t.Context(), Spec{Patterns: []string{c.pattern}, Dialect: c.dialect}, limits)
			var pattern *PatternError
			if !errors.As(err, &pattern) || string(pattern.Kind) != c.code {
				t.Fatalf("compile %q: %v, want %s", c.pattern, err, c.code)
			}
		})
	}
}
