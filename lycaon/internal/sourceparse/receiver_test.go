package sourceparse

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
)

// A call through a parameter receiver never binds to a same-named
// declaration. It stays in unresolved_calls under its own spelling as a
// dynamic receiver.
func TestReceiverCallsStayUnresolved(t *testing.T) {
	sample := grammar.Receivers["python"]
	registry := managed(t, workspace{sample.Path: sample.Text})
	const offered = "SELECT r.lang,r.support,u.support FROM capabilities r JOIN capabilities u ON u.lang=r.lang AND u.relation=r.relation AND u.construct<>r.construct WHERE r.relation='unresolved_calls' AND r.construct='receiver_call' ORDER BY r.lang"
	var langs []string
	for _, line := range strings.Split(strings.TrimSpace(registry.query(t, offered, 0)), "\n") {
		fields := strings.Split(line, "|")
		lang, receiver, support := fields[0], fields[1], fields[2]
		s, ok := grammar.Receivers[lang]
		if receiver != "supported" {
			if ok {
				t.Errorf("receiver obligation for %s, which has no receiver syntax", lang)
			}
			continue
		}
		langs = append(langs, lang)
		if !ok {
			t.Errorf("grammar %s with receiver syntax has no receiver obligation", lang)
			continue
		}
		t.Run(lang, func(t *testing.T) {
			files := workspace{s.Path: s.Text}
			requireWellFormed(t, files)
			start := strings.LastIndex(s.Text, s.Site)
			member := strings.Index(s.Site, s.Method)
			if start < 0 || member < 0 {
				t.Fatalf("invalid receiver marker")
			}
			status := 3
			if support == "supported" {
				status = 0
			}
			c := managed(t, files)
			decoys := fmt.Sprintf("SELECT count(*) FROM definitions WHERE name='%s'", s.Method)
			if got := c.query(t, decoys, status); got == "0\n" {
				t.Fatalf("no confusable declaration of %s", s.Method)
			}
			site := fmt.Sprintf("SELECT u.spelling,u.reason,u.bounded FROM unresolved_calls u JOIN nodes n ON n.id=u.site_id WHERE n.start_byte<=%d AND n.end_byte>=%d", start+member+len(s.Method), start+member)
			fields := strings.Split(strings.TrimSpace(c.query(t, site, status)), "|")
			if len(fields) != 3 || lastIdentifier(fields[0]) != s.Method || fields[1] != "dynamic_receiver" || fields[2] != "0" {
				t.Fatalf("receiver site recorded as %q", fields)
			}
			if got := c.query(t, "SELECT callee FROM calls", 3); got != "" {
				t.Fatalf("receiver call bound to %q", got)
			}
		})
	}
	for lang := range grammar.Receivers {
		if !slices.Contains(langs, lang) {
			t.Errorf("receiver obligation for %s, which the registry does not offer", lang)
		}
	}
}

func lastIdentifier(s string) string {
	end := strings.LastIndexFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' }) + 1
	begin := strings.LastIndexFunc(s[:end], func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' }) + 1
	return s[begin:end]
}
