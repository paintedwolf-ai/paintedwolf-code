package sourceparse

import (
	"maps"
	"testing"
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
		"beside a broken script":  `<script>` + code + `</script><script setup>function (</script>`,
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
