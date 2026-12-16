package sourceparse

import (
	"path"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
)

// A call through a bound module, or through a name imported from it,
// resolves to the provider's definition, and a member the provider does not
// define stays unresolved.
func TestModuleMemberCallsResolveToTheProvider(t *testing.T) {
	for _, m := range grammar.ModuleImports {
		for form, caller := range map[string]string{"module": m.CallerText, "named": m.NamedText} {
			t.Run(m.Lang+"/"+form, func(t *testing.T) {
				w := workspace{m.Provider: m.ProviderText, m.Caller: caller}
				r := w.inspect(t, graph.NewCacheWithBudget(nil), New())
				var defined []any
				for _, row := range r.Tables["definitions"] {
					if row[1] == "f" && row[4] == m.Provider {
						defined = append(defined, row[0])
					}
				}
				var resolved []any
				for _, row := range r.Tables["calls"] {
					if row[2] == m.Caller {
						resolved = append(resolved, row[7])
					}
				}
				if len(defined) != 1 || len(resolved) != 1 || resolved[0] != defined[0] || len(r.Tables["unresolved_calls"]) != 1 {
					t.Fatalf("f defined as %v; calls resolved to %v; unresolved=%v", defined, resolved, r.Tables["unresolved_calls"])
				}
			})
		}
	}
}

// JavaScript and TypeScript files share module names, so an omitted sibling
// could define the same module; the call must not resolve to the one left.
func TestOmittedSiblingModuleLeavesMemberCallsUnresolved(t *testing.T) {
	sibling := map[string]string{".js": ".ts", ".ts": ".js"}
	checked := 0
	for _, m := range grammar.ModuleImports {
		ext := path.Ext(m.Provider)
		other, shared := sibling[ext]
		if !shared {
			continue
		}
		t.Run(m.Lang, func(t *testing.T) {
			oversized := strings.Repeat(" ", graph.MaxFileBytes+1)
			w := workspace{m.Provider: m.ProviderText, m.Caller: m.CallerText, strings.TrimSuffix(m.Provider, ext) + other: oversized}
			r := w.inspect(t, graph.NewCacheWithBudget(nil), New())
			if len(r.Tables["calls"]) != 0 || len(r.Tables["unresolved_calls"]) != 2 {
				t.Fatalf("calls=%v unresolved=%v", r.Tables["calls"], r.Tables["unresolved_calls"])
			}
		})
		checked++
	}
	if checked == 0 {
		t.Fatal("no catalog entry shares a module namespace")
	}
}
