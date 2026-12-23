package textsearch

import (
	"errors"
	"github.com/lycaon/lycaon/internal/policycode"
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
		{Basic, `\(a`, policycode.GrepRegexInvalid.String()},
		{Basic, `a\)`, policycode.GrepRegexInvalid.String()},
		{Basic, `a\{1`, policycode.GrepRegexInvalid.String()},
		{Basic, `a\{2,1\}`, policycode.GrepRegexInvalid.String()},
		{Basic, `\1\(a\)`, policycode.GrepRegexInvalid.String()},
		{Basic, `\(a\1\)`, policycode.GrepRegexInvalid.String()},
		{Basic, `[a`, policycode.GrepRegexInvalid.String()},
		{Basic, `[[:nope:]]`, policycode.GrepRegexInvalid.String()},
		{Basic, `a\`, policycode.GrepRegexInvalid.String()},
		{Basic, `\d`, policycode.GrepRegexUnsupported.String()},
		{Basic, `a\{1001\}`, policycode.GrepRegexUnsupported.String()},
		{Basic, "\U0010FF01", policycode.GrepRegexUnsupported.String()},
		{Extended, `(a`, policycode.GrepRegexInvalid.String()},
		{Extended, `a)`, policycode.GrepRegexInvalid.String()},
		{Extended, `a{3,2}`, policycode.GrepRegexInvalid.String()},
		{Extended, `\n`, policycode.GrepRegexUnsupported.String()},
		{Perl, `(?R)`, policycode.GrepRegexUnsupported.String()},
		{Perl, `(?<=a+)b`, policycode.GrepRegexUnsupported.String()},
		{Perl, `[`, policycode.GrepRegexInvalid.String()},
		{Perl, `(?<name>a)`, policycode.GrepRegexUnsupported.String()},
		{Perl, `(?P<name>a)`, policycode.GrepRegexUnsupported.String()},
		{Perl, `(?i)a`, policycode.GrepRegexUnsupported.String()},
		{Perl, `(?>a)`, policycode.GrepRegexUnsupported.String()},
		{Perl, `(?(1)a|b)`, policycode.GrepRegexUnsupported.String()},
		{Perl, `(?C1)`, policycode.GrepRegexUnsupported.String()},
		{Perl, `(*FAIL)`, policycode.GrepRegexUnsupported.String()},
		{Perl, `a*+`, policycode.GrepRegexUnsupported.String()},
		{Perl, `\p{L}`, policycode.GrepRegexUnsupported.String()},
		{Perl, `\R`, policycode.GrepRegexUnsupported.String()},
		{Perl, `\1(a)`, policycode.GrepRegexUnsupported.String()},
		{Perl, `(a\1)`, policycode.GrepRegexUnsupported.String()},
		{Perl, `\2(a)`, policycode.GrepRegexInvalid.String()},
		{Perl, `a{2,1}`, policycode.GrepRegexInvalid.String()},
		{Perl, `a{,2}`, policycode.GrepRegexUnsupported.String()},
		{Perl, `a**`, policycode.GrepRegexInvalid.String()},
		{Perl, `*a`, policycode.GrepRegexInvalid.String()},
		{Perl, `(?<=a(?:b|cd))x`, policycode.GrepRegexUnsupported.String()},
		{Perl, `(?=a)*`, policycode.GrepRegexUnsupported.String()},
		{Perl, `a)`, policycode.GrepRegexInvalid.String()},
		{Basic, `a\{1,x\}`, policycode.GrepRegexInvalid.String()},
		{Basic, `a\{40000\}`, policycode.GrepRegexInvalid.String()},
		{Basic, `a\{2\}*`, policycode.GrepRegexUnsupported.String()},
		{Basic, `a*\{2\}`, policycode.GrepRegexUnsupported.String()},
		{Basic, `a\}`, policycode.GrepRegexInvalid.String()},
		{Basic, `\{1\}`, policycode.GrepRegexInvalid.String()},
		{Basic, "[\U0010FF01]", policycode.GrepRegexUnsupported.String()},
		{Basic, `[[:alpha:]`, policycode.GrepRegexInvalid.String()},
		{Basic, `[[:alpha`, policycode.GrepRegexInvalid.String()},
		{Extended, "\\\U0010FF01", policycode.GrepRegexUnsupported.String()},
		{Extended, `a{2}{3}`, policycode.GrepRegexUnsupported.String()},
		{Perl, `\x{110000}`, policycode.GrepRegexInvalid.String()},
		{Perl, `\x{41`, policycode.GrepRegexInvalid.String()},
		{Perl, `\xZ`, policycode.GrepRegexInvalid.String()},
		{Perl, `[\D]`, policycode.GrepRegexUnsupported.String()},
		{Perl, `[\q]`, policycode.GrepRegexUnsupported.String()},
		{Perl, `[[:nope:]]`, policycode.GrepRegexInvalid.String()},
		{Perl, `[a-\d]`, policycode.GrepRegexInvalid.String()},
		{Perl, `[a-[:digit:]]`, policycode.GrepRegexInvalid.String()},
		{Perl, `[a`, policycode.GrepRegexInvalid.String()},
		{Perl, `[a\`, policycode.GrepRegexInvalid.String()},
		{Perl, `(a)\12`, policycode.GrepRegexUnsupported.String()},
		{Perl, `(a)(?<=\1)`, policycode.GrepRegexUnsupported.String()},
		{Perl, `(?#comment)`, policycode.GrepRegexUnsupported.String()},
		{Perl, `(a`, policycode.GrepRegexInvalid.String()},
		{Perl, "a\xff", policycode.GrepRegexInvalid.String()},
		{Perl, "[\xff]", policycode.GrepRegexInvalid.String()},
		{Perl, `a\`, policycode.GrepRegexInvalid.String()},
		{Perl, `a{1001}`, policycode.GrepRegexUnsupported.String()},
		{Perl, `a?+`, policycode.GrepRegexUnsupported.String()},
		{Perl, `a{2}{3}`, policycode.GrepRegexInvalid.String()},
		{Perl, `{2}`, policycode.GrepRegexInvalid.String()},
		{Fixed, "\xff", ""},
		{RE2, `a(b`, policycode.GrepRegexInvalid.String()},
		{RE2, `(a)\1`, policycode.GrepRegexInvalid.String()},
		{RE2, `(?<=a)b`, policycode.GrepRegexInvalid.String()},
	} {
		t.Run(string(c.dialect)+" "+c.pattern, func(t *testing.T) {
			if c.code == "" {
				// Fixed strings are exact bytes until -i or -w makes them a pattern.
				if _, err := Compile(t.Context(), Spec{Patterns: []string{c.pattern}, Dialect: c.dialect}, limits); err != nil {
					t.Fatalf("exact bytes: %v", err)
				}
				_, err := Compile(t.Context(), Spec{Patterns: []string{c.pattern}, Dialect: c.dialect, IgnoreCase: true}, limits)
				var pattern *PatternError
				if !errors.As(err, &pattern) || pattern.Code.String() != policycode.GrepRegexUnsupported.String() || !strings.Contains(err.Error(), policycode.GrepRegexUnsupported.String()) {
					t.Fatalf("folded invalid UTF-8: %v", err)
				}
				return
			}
			_, err := Compile(t.Context(), Spec{Patterns: []string{c.pattern}, Dialect: c.dialect}, limits)
			var pattern *PatternError
			if !errors.As(err, &pattern) || pattern.Code.String() != c.code {
				t.Fatalf("compile %q: %v, want %s", c.pattern, err, c.code)
			}
		})
	}
}
