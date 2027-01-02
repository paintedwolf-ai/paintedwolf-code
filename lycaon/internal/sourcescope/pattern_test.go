package sourcescope

import (
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing/format/gitignore"
)

// A rule means the same however it is compared: every way to write a rule
// gives what the ignore library gives, for every path up to three parts.
func TestRulesMeanWhatTheLibrarySays(t *testing.T) {
	names := []string{"", "a", "a.o", ".o", "o"}
	var rules []string
	for _, before := range []string{"", "!", "/", "!/", "**/", "b/"} {
		for _, name := range []string{"", "a", "*", "*.o", "*o", "a*", "*a*", "?", "[a]", "a.o", `\a`, `\*`, "**"} {
			for _, after := range []string{"", "/", " ", "/ ", `\ `, "/b", "/**"} {
				rules = append(rules, before+name+after)
			}
		}
	}
	var paths [][]string
	for _, first := range append(names, "b") {
		paths = append(paths, []string{first})
		for _, second := range names {
			paths = append(paths, []string{first, second}, []string{first, second, "a"}, []string{first, second, "b.o"})
		}
	}
	quick := 0
	for _, rule := range rules {
		for _, domain := range [][]string{nil, {"a"}, {"b", "a"}} {
			got, want := parsePattern(rule, domain), gitignore.ParsePattern(rule, domain)
			if _, ok := got.(*namePattern); ok {
				quick++
			}
			for _, path := range paths {
				for _, isDir := range []bool{false, true} {
					if a, b := got.Match(path, isDir), want.Match(path, isDir); a != b {
						t.Errorf("rule %q of %q for %q (folder %t) gives %d, want %d", rule, strings.Join(domain, "/"), strings.Join(path, "/"), isDir, a, b)
					}
				}
			}
		}
	}
	if quick == 0 || quick == 3*len(rules) {
		t.Errorf("%d of %d rules are names", quick, 3*len(rules))
	}
}
