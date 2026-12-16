package sourceparse

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
)

// A call through a run-time receiver never binds to a same-named
// declaration. Where a grammar enumerates call sites completely, the site
// stays in unresolved_calls under its own spelling; elsewhere its absence
// is reported as incomplete evidence.
func TestReceiverCallsStayUnresolved(t *testing.T) {
	sample := grammar.Receivers["python"]
	registry := managed(t, workspace{sample.Path: sample.Text})
	const callable = "SELECT lang,support FROM capabilities WHERE relation='unresolved_calls' AND support<>'inapplicable' ORDER BY lang"
	var langs []string
	for _, line := range strings.Split(strings.TrimSpace(registry.query(t, callable, 0)), "\n") {
		lang, support, _ := strings.Cut(line, "|")
		langs = append(langs, lang)
		if _, none := grammar.NoReceiver[lang]; none {
			continue
		}
		s, ok := grammar.Receivers[lang]
		if !ok {
			t.Errorf("callable grammar %s has no receiver obligation", lang)
			continue
		}
		t.Run(lang, func(t *testing.T) {
			files := workspace{s.Path: s.Text}
			requireWellFormed(t, files)
			start := strings.LastIndex(s.Text, s.Site)
			if start < 0 || !strings.Contains(s.Site, s.Method) {
				t.Fatalf("invalid receiver marker")
			}
			c := managed(t, files)
			decoys := fmt.Sprintf("SELECT count(*) FROM definitions WHERE name='%s'", s.Method)
			if got := c.query(t, decoys, map[bool]int{true: 0, false: 3}[support == "supported"]); got == "0\n" {
				t.Fatalf("no confusable declaration of %s", s.Method)
			}
			if got := c.query(t, "SELECT callee FROM calls", 3); got != "" {
				t.Fatalf("receiver call bound to %q", got)
			}
			site := fmt.Sprintf("SELECT u.spelling,u.bounded FROM unresolved_calls u JOIN nodes n ON n.id=u.site_id WHERE n.start_byte<=%d AND n.end_byte>=%d", start+strings.Index(s.Site, s.Method)+len(s.Method), start+strings.Index(s.Site, s.Method))
			status := 3
			if support == "supported" {
				status = 0
			}
			got := strings.TrimSpace(c.query(t, site, status))
			if got == "" {
				if status == 0 {
					t.Fatalf("complete enumeration omitted %s", s.Site)
				}
				return
			}
			spelling, bounded, _ := strings.Cut(got, "|")
			if bounded != "0" || lastIdentifier(spelling) != s.Method {
				t.Fatalf("receiver site recorded as %q", got)
			}
		})
	}
	for lang := range grammar.Receivers {
		if !slices.Contains(langs, lang) {
			t.Errorf("receiver obligation for %s, which has no callable model", lang)
		}
	}
	for lang := range grammar.NoReceiver {
		if !slices.Contains(langs, lang) {
			t.Errorf("receiver exclusion for %s, which has no callable model", lang)
		}
	}
}

func lastIdentifier(s string) string {
	end := strings.LastIndexFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' }) + 1
	begin := strings.LastIndexFunc(s[:end], func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' }) + 1
	return s[begin:end]
}
