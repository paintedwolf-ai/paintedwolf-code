package sourceparse

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation/relationtest"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
)

// A call through a parameter receiver never binds to a same-named
// declaration. It stays in unresolved_calls under its own spelling as a
// dynamic receiver. An incomplete calls read reports how many such sites
// it left out; an incomplete read of another relation reports none.
func TestReceiverCallsStayUnresolved(t *testing.T) {
	sample := grammar.Receivers["python"]
	registry := managed(t, workspace{sample.Path: sample.Text})
	const callable = "SELECT lang,support FROM capabilities WHERE relation='unresolved_calls' AND support<>'inapplicable' ORDER BY lang"
	var langs []string
	controls := 0
	for _, line := range strings.Split(strings.TrimSpace(registry.query(t, callable, 0)), "\n") {
		lang, support, _ := strings.Cut(line, "|")
		langs = append(langs, lang)
		_, none := grammar.NoReceiver[lang]
		s, ok := grammar.Receivers[lang]
		if none == ok {
			t.Errorf("callable grammar %s needs exactly one of a receiver obligation or a no-receiver reason", lang)
			continue
		}
		if none {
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
			got, defRes := c.queryResult(t, decoys, status)
			if got == "0\n" {
				t.Fatalf("no confusable declaration of %s", s.Method)
			}
			// An incomplete read that never touches calls names no call sites.
			if status == 3 {
				controls++
				if defRes.UnresolvedCalls != 0 {
					t.Fatalf("definitions read counts %d unresolved calls", defRes.UnresolvedCalls)
				}
			}
			site := fmt.Sprintf("SELECT u.spelling,u.reason,u.bounded FROM unresolved_calls u JOIN nodes n ON n.id=u.site_id WHERE n.start_byte<=%d AND n.end_byte>=%d", start+member+len(s.Method), start+member)
			fields := strings.Split(strings.TrimSpace(c.query(t, site, status)), "|")
			if len(fields) != 3 || lastIdentifier(fields[0]) != s.Method || fields[1] != "dynamic_receiver" || fields[2] != "0" {
				t.Fatalf("receiver site recorded as %q", fields)
			}
			sitesText := strings.TrimSpace(c.query(t, "SELECT count(*) FROM unresolved_calls", status))
			wantSites, err := strconv.ParseInt(sitesText, 10, 64)
			if err != nil {
				t.Fatalf("invalid unresolved_calls count %q: %v", sitesText, err)
			}
			out, callRes := c.queryResult(t, "SELECT callee FROM calls", 3)
			if out != "" {
				t.Fatalf("receiver call bound to %q", out)
			}
			if callRes.UnresolvedCalls != wantSites {
				t.Fatalf("incomplete calls read reported %d unresolved sites, want %d", callRes.UnresolvedCalls, wantSites)
			}
		})
	}
	if controls == 0 {
		t.Error("no grammar has an incomplete read outside calls")
	}
	for lang := range grammar.Receivers {
		if !slices.Contains(langs, lang) {
			t.Errorf("receiver obligation for %s, which has no callable model", lang)
		}
	}
	for lang := range grammar.NoReceiver {
		if !slices.Contains(langs, lang) {
			t.Errorf("no-receiver reason for %s, which has no callable model", lang)
		}
	}
}

func (c *command) queryResult(t *testing.T, sql string, status int) (string, shell.Result) {
	t.Helper()
	c.generation++
	var out, stderr bytes.Buffer
	res, err := shell.Run(t.Context(), shell.Invocation{Args: []string{"/db/sample.db", sql}, Stdout: &out, Stderr: &stderr, Broker: c.broker, Budget: c, OperationID: fmt.Sprint(c.generation)})
	if err != nil || res.Status != status {
		t.Fatalf("SQL %s: status %d, want %d; err=%v stderr=%s", sql, res.Status, status, err, &stderr)
	}
	return out.String(), res
}

func lastIdentifier(s string) string {
	end := strings.LastIndexFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' }) + 1
	begin := strings.LastIndexFunc(s[:end], func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' }) + 1
	return s[begin:end]
}

// Every reason a grammar emits for an unresolved site has a documented
// meaning.
func TestUnresolvedReasonsAreDocumented(t *testing.T) {
	w := workspace{}
	for _, s := range grammar.Samples {
		w["samples/"+s.Lang+"/"+s.Path] = s.Text
	}
	for lang, s := range grammar.Receivers {
		w["receivers/"+lang+"/"+s.Path] = s.Text
	}
	c := managed(t, w)
	// Partial grammars make the read incomplete; the rows present still count.
	out, _ := c.queryResult(t, "SELECT DISTINCT reason FROM unresolved_calls ORDER BY reason", 3)
	known := map[string]bool{}
	for _, r := range relationtest.UnresolvedReasons() {
		if known[r.Name] {
			t.Errorf("reason %s defined twice", r.Name)
		}
		known[r.Name] = true
	}
	reasons := strings.Fields(out)
	for _, reason := range reasons {
		if !known[reason] {
			t.Errorf("unresolved reason %s has no documented meaning", reason)
		}
	}
	if !slices.Contains(reasons, "dynamic_receiver") {
		t.Fatalf("samples emitted no receiver site: %v", reasons)
	}
}
