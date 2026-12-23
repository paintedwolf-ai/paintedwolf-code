package repomap

import (
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

func TestNavigationFactsUseExactScriptAttributes(t *testing.T) {
	const code = "function greet() {\n  dispatch()\n}\n"
	for _, host := range []string{"html", "vue"} {
		for _, tc := range []struct {
			label, attributes, language string
			gap                         string // declared language of a skipped region
		}{
			{"default", "setup", "javascript", ""},
			{"spaced", `setup lang = "ts"`, "typescript", ""},
			{"unquoted", "lang=ts setup", "typescript", ""},
			{"tsx", `lang='tsx'`, "tsx", ""},
			{"data", `data-lang="ts"`, "javascript", ""},
			{"value", `title='lang="ts"'`, "javascript", ""},
			{"module", "type=module", "javascript", ""},
			{"unknown", `lang='coffee'`, "", "coffee"},
			{"data-only", `type="application/ld+json"`, "", ""},
			{"import map", `type=importmap`, "", ""},
			{"unknown type", `type="text/x-other"`, "", "text/x-other"},
			{"conflicting", `type="text/javascript" lang="ts"`, "", "ts"},
			{"repeated", `lang="ts" lang="js"`, "", "js"},
		} {
			t.Run(host+"/"+tc.label, func(t *testing.T) {
				prefix := "<script " + tc.attributes + ">"
				src := []byte(prefix + code + "</script>\n")
				var parses atomic.Int32
				var child atomic.Pointer[gotreesitter.Language]
				ctx := WithAnalysisScope(tsparse.WithParseObserver(t.Context(), func(l *gotreesitter.Language, body []byte) {
					parses.Add(1)
					if string(body) == code {
						child.Store(l)
					}
				}), "v1")
				entry := *grammars.DetectLanguageByName(host)
				visits := 0
				var gaps []EmbeddedGap
				err := BorrowFacts(ctx, entry, src, NavigationFacts, func(_ *gotreesitter.Tree, f TreeFacts) error {
					visits++
					gaps = f.Gaps
					if tc.language == "" {
						return nil
					}
					for _, call := range f.Calls {
						if call.Name == "dispatch" && call.Line == 2 && call.StartByte == strings.Index(string(src), "dispatch") {
							return nil
						}
					}
					return errors.New("missing mapped dispatch")
				})
				testutil.FailErr(t, "host and child", err)
				var want []EmbeddedGap
				if tc.gap != "" {
					want = []EmbeddedGap{{Element: EmbedScript, Language: tc.gap, Reason: EmbedUnsupported, FirstLine: 1, LastLine: 4}}
				}
				if !slices.Equal(gaps, want) {
					t.Fatalf("gaps = %+v, want %+v", gaps, want)
				}
				if tc.language == "" {
					if visits != 1 || parses.Load() != 1 {
						t.Fatalf("skipped region: %d hosts %d parses", visits, parses.Load())
					}
					requireDrained(t, ctx, 1)
					return
				}
				if want := grammars.DetectLanguageByName(tc.language).Language(); parses.Load() != 2 || visits != 1 || child.Load() != want {
					t.Fatalf("wanted one host and one %s child: %d parses %d hosts", tc.language, parses.Load(), visits)
				}
				requireDrained(t, ctx, 2)
			})
		}
	}
}

func TestScriptSetupRequiresExactAttribute(t *testing.T) {
	var a EmbedAttributes
	a.Add("data-setup")
	a.Add(`title="setup"`)
	if a.Setup() {
		t.Fatal("accepted lookalike setup")
	}
	a.Add("setup")
	if !a.Setup() {
		t.Fatal("lost setup flag")
	}
	a.Add(`:lang="value"`)
	if a.ScriptLanguage() != "" {
		t.Fatal("resolved dynamic script")
	}
}

// Each unreadable region is one gap, and never costs the facts of its host,
// its siblings or the well-formed part of the region itself.
func TestEmbeddedGapsKeepSiblingFacts(t *testing.T) {
	const good = "<script>function kept() { dispatch() }</script>\n"
	for _, host := range []string{"html", "vue"} {
		entry := *grammars.DetectLanguageByName(host)
		facts := func(src string) TreeFacts {
			var got TreeFacts
			testutil.FailErr(t, "borrow "+host, BorrowFacts(t.Context(), entry, []byte(src), NavigationFacts, func(_ *gotreesitter.Tree, f TreeFacts) error {
				got = f
				return nil
			}))
			return got
		}
		alone := facts(good)
		for _, tc := range []struct {
			region string
			gaps   []EmbeddedGap
		}{
			{`<script type="application/ld+json">{"a": 1}</script>`, nil},
			{`<style>.a { color: red }</style>`, nil},
			{`<style lang="scss">$a: 1; .b { color: $a }</style>`, []EmbeddedGap{{EmbedStyle, "scss", EmbedUnsupported, 2, 2}}},
			{`<style>.a { color: } }}</style>`, []EmbeddedGap{{EmbedStyle, "css", EmbedMalformed, 2, 2}}},
			{`<script lang="coffee">f = -> 1</script>`, []EmbeddedGap{{EmbedScript, "coffee", EmbedUnsupported, 2, 2}}},
			{`<script>function (</script>`, []EmbeddedGap{{EmbedScript, "javascript", EmbedMalformed, 2, 2}}},
		} {
			got := facts(good + tc.region + "\n")
			if !slices.Equal(got.Gaps, tc.gaps) {
				t.Errorf("%s %s: gaps = %+v, want %+v", host, tc.region, got.Gaps, tc.gaps)
			}
			for _, call := range alone.Calls {
				if !slices.Contains(got.Calls, call) {
					t.Errorf("%s %s: lost sibling call %+v", host, tc.region, call)
				}
			}
			if len(alone.Calls) == 0 || len(got.Callables) < len(alone.Callables) {
				t.Errorf("%s %s: lost sibling callables", host, tc.region)
			}
		}
	}
}
