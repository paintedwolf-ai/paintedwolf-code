package repomap

import (
	"bytes"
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

func TestBorrowNavigationUsesExactScriptAttributes(t *testing.T) {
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
				ctx := WithAnalysisScope(tsparse.WithParseObserver(t.Context(), func(*gotreesitter.Language, []byte) { parses.Add(1) }), "v1")
				entry := *grammars.DetectLanguageByName(host)
				regions, visits := 0, 0
				var gaps []EmbeddedGap
				err := BorrowNavigation(ctx, entry, src, func(start, end int, language string, tree *gotreesitter.Tree, f TreeFacts) error {
					regions++
					if language != tc.language || start != len(prefix) || end != len(prefix)+len(code) || !bytes.Equal(tree.Source(), src[start:end]) || len(f.Definitions) == 0 || f.Definitions[0].Name != "greet" {
						t.Errorf("unexpected child %s [%d,%d), declarations %+v", language, start, end, f.Definitions)
					}
					return nil
				}, func(_ *gotreesitter.Tree, f TreeFacts) error {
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
					if regions != 0 || visits != 1 || parses.Load() != 1 {
						t.Fatalf("skipped region: %d children %d hosts %d parses", regions, visits, parses.Load())
					}
					requireDrained(t, ctx, 1)
					return
				}
				if parses.Load() != 2 || regions != 1 || visits != 1 {
					t.Fatalf("wanted one host and one child: %d parses %d children %d hosts", parses.Load(), regions, visits)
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
	if a.ScriptLanguage("javascript") != "" {
		t.Fatal("resolved dynamic script")
	}
}

// Exercise two navigation consumers in a known order inside one sealed
// cohort. A prior declaration/navigation visitor cannot validate a later
// consumer's source captures or keep borrowed child trees alive for it.
func TestCachedNavigationChecksReleasedChildren(t *testing.T) {
	for _, host := range []string{"html", "vue"} {
		t.Run(host, func(t *testing.T) {
			src := []byte("<script setup>function run(){ dispatch() }</script>\n<style>div { color: red; }</style>")
			var parses atomic.Int32
			ctx := WithAnalysisScope(tsparse.WithParseObserver(t.Context(), func(*gotreesitter.Language, []byte) { parses.Add(1) }), "v1")
			entry := *grammars.DetectLanguageByName(host)
			slot := defaultTaggerCache.slot(entry)
			err := BorrowFacts(ctx, entry, src, DefinitionFacts, func(tree *gotreesitter.Tree, defs TreeFacts) error {
				w := borrowWork{tree: tree, defs: &defs}
				seen, hosts := 0, 0
				visit := func(tree *gotreesitter.Tree, f TreeFacts) error {
					hosts++
					if tree != w.tree || len(f.Calls) == 0 {
						return errors.New("cached host changed")
					}
					return nil
				}
				if err := w.consume(ctx, host, slot, NavigationFacts, nil, visit); err != nil {
					return err
				}
				rejected := errors.New("child declined")
				region := func(start, end int, lang string, child *gotreesitter.Tree, _ TreeFacts) error {
					seen++
					if !bytes.Equal(child.Source(), src[start:end]) || (seen == 1 && lang != "javascript") || (seen == 2 && lang != "css") {
						return errors.New("wrong child range")
					}
					if seen == 2 {
						return rejected
					}
					return nil
				}
				if err := w.consume(ctx, host, slot, NavigationFacts, region, visit); !errors.Is(err, rejected) {
					t.Errorf("expected child refusal, got %v", err)
				}
				if hosts != 1 || seen != 2 || parses.Load() != 5 {
					t.Errorf("got %d hosts, %d projected children, %d parses", hosts, seen, parses.Load())
				}
				return w.consume(ctx, host, slot, NavigationFacts, nil, visit)
			})
			testutil.FailErr(t, "revisit host after child refusal", err)
			requireDrained(t, ctx, 5)
		})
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
			testutil.FailErr(t, "borrow "+host, BorrowNavigation(t.Context(), entry, []byte(src), nil, func(_ *gotreesitter.Tree, f TreeFacts) error {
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
