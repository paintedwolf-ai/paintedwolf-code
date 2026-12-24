package sourceparse

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/repomap"
)

// writtenFact is a call or a function by where it is written.
type writtenFact struct {
	kind, name string
	line       int64
}

func writtenFacts(f pathFacts) map[writtenFact]int {
	out := map[writtenFact]int{}
	for d, n := range f.definitions {
		if d.kind == "function" {
			out[writtenFact{"function", d.name, d.line}] += n
		}
	}
	for c, n := range f.calls {
		out[writtenFact{"call", c.callee[len(c.callee)-1:], c.line}] += n
	}
	for reason, n := range f.reasons {
		out[writtenFact{"unresolved", reason, 0}] += n
	}
	return out
}

// The tag a script is written in changes neither what it defines nor what it
// calls, and a script that cannot be read takes no facts from its siblings.
func TestVueScriptsHaveTheFactsOfAScriptFile(t *testing.T) {
	t.Parallel()
	const code = "function f(){ return 1 }\nfunction g(){ return f() }\nfunction h(){ return missing() }\n"
	whole, _ := analyses(t, workspace{"a.ts": code}, "a.ts")
	want := writtenFacts(factsAt(t, whole, "a.ts"))
	if len(want) != 5 {
		t.Fatalf("script file facts %v", want)
	}
	for name, vue := range map[string]string{
		"ordinary":                `<script>` + code + `</script>`,
		"ordinary typescript":     `<script lang="ts">` + code + `</script>`,
		"setup":                   `<script setup>` + code + `</script>`,
		"beside another language": `<script setup>` + code + `</script><script lang="coffee">f = 1</script>`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			full, scoped := analyses(t, workspace{"a.vue": vue}, "a.vue")
			scoped["whole documents"] = full
			for mode, snap := range scoped {
				if got := writtenFacts(factsAt(t, snap, "a.vue")); !maps.Equal(got, want) {
					t.Errorf("%s: got %v, want %v", mode, got, want)
				}
			}
		})
	}
}

// A script with a syntax error keeps what is whole in it, and what it lost can
// be what another script calls.
func TestVueScriptWithASyntaxError(t *testing.T) {
	t.Parallel()
	files := workspace{"a.vue": "<script>\nfunction f(){ return 1 }\nfunction g(){ return f() }\nlet = = lost(;\n</script>\n<script setup>\nfunction h(){ return lost() }\nfunction k(){ return f() }\n</script>\n"}
	want := []string{
		"a.vue:3 function a.vue:2",
		"a.vue:7 parse_recovery",
		"a.vue:8 function a.vue:2",
	}
	if got := callTargets(t, files); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	assertDocAndSummaryParity(t, "vue with an error", files)
}

// A region that is not read is one gap. Data and styles hold no code.
func TestVueRegionsWithoutFactsAreGaps(t *testing.T) {
	t.Parallel()
	const sibling = "<script>function f(){ return 1 }\nfunction g(){ return f() }</script>\n"
	for name, tc := range map[string]struct {
		text string
		gaps []string
	}{
		"data":             {`<script type="application/ld+json">{"a": 1}</script>`, nil},
		"import map":       {`<script type=importmap>{}</script>`, nil},
		"style":            {`<style lang="scss">$a: 1;</style>`, nil},
		"other language":   {`<script lang="coffee">f = -> 1</script>`, []string{regionLanguage}},
		"unknown type":     {`<script type="text/x-other">f</script>`, []string{regionLanguage}},
		"up to the limit":  {strings.Repeat("<script>1</script>", repomap.MaxEmbeddedRegions-1), nil},
		"beyond the limit": {strings.Repeat("<script>1</script>", repomap.MaxEmbeddedRegions+1), []string{regionLimit}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			snap := loadTables(t, workspace{"a.vue": sibling + tc.text}, "calls", "diagnostics")
			if n := len(snap.Tables["calls"]); n != 1 {
				t.Errorf("%d calls beside the region, want 1", n)
			}
			var gaps []string
			cols := schemaCols(t, "diagnostics")
			for _, row := range snap.Tables["diagnostics"] {
				if reason := reqString(t, row, cols, "reason"); reqString(t, row, cols, "relation") == "calls" && (reason == regionLanguage || reason == regionLimit) {
					gaps = append(gaps, reason)
				}
			}
			if !slices.Equal(gaps, tc.gaps) {
				t.Errorf("gaps %q, want %q", gaps, tc.gaps)
			}
		})
	}
}
