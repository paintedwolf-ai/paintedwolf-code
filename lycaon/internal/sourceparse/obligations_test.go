package sourceparse

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
)

// Every language has a registered complete-zero syntax witness, a real
// semantic edge, and a broken source. A parser recovery cannot certify
// absence, even when no facts are emitted for the invalid input.
func TestEditedSemanticTargets(t *testing.T) {
	for _, lang := range filekind.SupportedLanguages() {
		t.Run(lang, func(t *testing.T) {
			tc, ok := editable[lang]
			if lang == "promql" {
				tc.Path = "metric.promql"
				tc.Source = `rate(metric{label="metric"}[5m])`
			} else if !ok {
				t.Fatalf("missing target for %s", lang)
			}
			// Put both declarations before the use so the edit changes
			// the reference and keeps both candidate definitions in scope.
			if lang == "html" {
				tc.Source = `<input id="old"><input id="other"><label for="old">Name</label>`
			}
			if lang == "yaml" {
				tc.Source = "a: &old 1\nc: &other 2\nb: *old\n"
			}
			w := workspace{tc.Path: tc.Source}
			c := managed(t, w)
			for pass := range 2 {
				text := tc.Source
				target := "old"
				if pass > 0 {
					target = "other"
					switch lang {
					case "json":
						text = `{"old":100,"other":3}`
					case "promql":
						text = `rate(other{label="metric"}[5m])`
					default:
						k := strings.LastIndex(text, "old")
						if k < 0 || k == strings.Index(text, "old") {
							t.Fatal("missing independent use")
						}
						text = text[:k] + target + text[k+3:]
					}
				}
				w[tc.Path] = text
				cold := c.p.ParseCount()
				links := "SELECT site_id,callee_id FROM calls"
				switch lang {
				case "promql":
					const selector = "SELECT s.start_byte,s.end_byte,d.start_byte FROM edges e JOIN nodes s ON s.id=e.source_id JOIN nodes d ON d.id=e.target_id WHERE e.kind='selector_input'"
					if got, want := c.query(t, selector, 3), fmt.Sprintf("5|%d|0\n", len(text)-1); got != want {
						t.Fatalf("selector %q want %q", got, want)
					}
				case "json":
					const pointer = "SELECT n.start_byte,p.kind FROM nodes n JOIN nodes p ON p.id=n.parent_id WHERE n.name='/other' AND n.kind='number'"
					if got, want := c.query(t, pointer, 0), fmt.Sprintf("%d|pair\n", len(text)-2); got != want {
						t.Fatalf("pointer %q want %q", got, want)
					}
				default:
					switch lang {
					case "dockerfile", "hcl", "html", "proto", "xml", "yaml":
						links = "SELECT id,target_id FROM refs"
					}
					q := `WITH RECURSIVE links(site,target) AS (` + links + `),
 parents(site,id) AS (SELECT site,site FROM links UNION SELECT p.site,n.parent_id FROM parents p JOIN nodes n ON n.id=p.id WHERE n.parent_id IS NOT NULL)
 SELECT d.name,count(DISTINCT p.site),sum(n.parent_id IS NULL) FROM links l JOIN definitions d ON d.id=l.target JOIN parents p USING(site) JOIN nodes n ON n.id=p.id GROUP BY d.name ORDER BY d.name`
					if got, want := c.query(t, q, 0), target+"|1|1\n"; got != want {
						t.Fatalf("binding %q want %q", got, want)
					}
					other := "other"
					if pass > 0 {
						other = "old"
					}
					if got := c.query(t, "SELECT count(*) FROM ("+q+") WHERE name='"+other+"'", 0); got != "0\n" {
						t.Fatalf("conflicting binding %q", got)
					}
				}
				before := c.p.ParseCount()
				if before <= cold {
					t.Fatalf("source revision did not require a new parse")
				}
				const empty = "SELECT count(*) FROM nodes WHERE start_byte<0 OR end_byte<start_byte;"
				if got := c.query(t, empty, 0); got != "0\n" {
					t.Fatalf("invalid spans %q", got)
				}
				if c.p.ParseCount() != before {
					t.Fatalf("reparsed warm source %d -> %d", before, c.p.ParseCount())
				}
			}
		})
	}
}

func TestGrammarRecoveryIsPartial(t *testing.T) {
	broken := map[string]string{
		"html":       "<input id=\"",
		"vue":        "<script setup>function f( {</script>",
		"xml":        "<a><b></a>",
		"dockerfile": "FROM\n",
		"yaml":       "a: \"unterminated\n",
		"php":        "<?php function bad( {",
		"hack":       "<?hh\nfunction bad( {",
		"json":       "{\"x\":[",
		"promql":     "rate(metric[",
	}
	for _, sample := range grammar.Samples {
		t.Run(sample.Lang, func(t *testing.T) {
			text := broken[sample.Lang]
			if text == "" {
				text = sample.Text + "\n({\n"
			}
			w := workspace{sample.Path: text}
			c := managed(t, w)
			const q = "SELECT count(*) FROM nodes WHERE end_byte<start_byte;"
			if got := c.query(t, q, 3); got != "0\n" {
				t.Fatalf("unexpected source rows %q", got)
			}
			if got := c.query(t, "SELECT count(*) FROM coverage WHERE relation='nodes' AND complete=0", 0); got != "1\n" {
				t.Fatalf("missing parser gap %q", got)
			}
			w[sample.Path] = sample.Text
			if got := c.query(t, q, 0); got != "0\n" {
				t.Fatalf("invalid clean input %q", got)
			}
		})
	}
}
