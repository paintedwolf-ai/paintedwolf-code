package sourceparse

import (
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
)

// Every grammar the registry gives imports and calls declares, for each
// import form, a fixture or why its language lacks that form. A call
// through a fixture's form resolves to the provider's definition and a
// member the provider lacks stays unresolved; where the form binds nothing,
// neither call resolves and the registry names the form as unbound.
func TestImportFormsFollowTheRegistry(t *testing.T) {
	fixtures := map[[2]string]grammar.ImportForm{}
	for _, m := range grammar.ImportForms {
		key := [2]string{m.Lang, m.Form}
		if _, dup := fixtures[key]; dup || !slices.Contains(grammar.Forms, m.Form) {
			t.Fatalf("fixture %s/%s is duplicated or names no form", m.Lang, m.Form)
		}
		fixtures[key] = m
	}
	registry := managed(t, workspace{"a.py": "def f():\n    return 1\n"})
	const offered = "SELECT lang,support,reason FROM capabilities WHERE relation='imports' AND support<>'inapplicable' AND lang IN (SELECT lang FROM capabilities WHERE relation='calls' AND support<>'inapplicable') ORDER BY lang"
	langs := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(registry.query(t, offered, 0)), "\n") {
		fields := strings.SplitN(line, "|", 3)
		lang, support, reason := fields[0], fields[1], fields[2]
		langs[lang] = true
		var unbound []string
		for _, form := range grammar.Forms {
			m, has := fixtures[[2]string{lang, form}]
			_, none := grammar.NoImportForm[lang][form]
			if has == none {
				t.Errorf("%s needs exactly one of a %s import fixture or a reason its language has none", lang, form)
				continue
			}
			if has && !importBinds(t, m) {
				unbound = append(unbound, form)
			}
		}
		if len(unbound) > 0 && (support != "partial" || reason != graph.ImportReason(unbound)) {
			t.Errorf("%s binds no names through %v but the registry reports %s: %s", lang, unbound, support, reason)
		}
		if len(unbound) == 0 && strings.HasPrefix(reason, graph.ImportReason(nil)) {
			t.Errorf("%s binds every import form but the registry reports %s", lang, reason)
		}
	}
	for key := range fixtures {
		if !langs[key[0]] {
			t.Errorf("import fixture for %s, which the registry gives no imports and calls", key[0])
		}
	}
	for lang := range grammar.NoImportForm {
		if !langs[lang] {
			t.Errorf("import form reasons for %s, which the registry gives no imports and calls", lang)
		}
	}
}

// importBinds reports whether the call through the fixture's import form
// resolves to the provider's member while the missing member stays
// unresolved. A form that binds nothing leaves both calls unresolved; any
// other outcome fails.
func importBinds(t *testing.T, m grammar.ImportForm) bool {
	t.Helper()
	files := workspace{m.Provider: m.ProviderText, m.Caller: m.CallerText}
	requireWellFormed(t, files)
	r := files.inspect(t, graph.NewCacheWithBudget(nil), New())
	// A grammar may record more than one definition row for a name.
	defined, callerG, callerH := map[any]bool{}, map[any]bool{}, map[any]bool{}
	for _, row := range r.Tables["definitions"] {
		switch {
		case row[1] == m.Member && row[4] == m.Provider:
			defined[row[0]] = true
		case row[1] == "g" && row[4] == m.Caller:
			callerG[row[0]] = true
		case row[1] == "h" && row[4] == m.Caller:
			callerH[row[0]] = true
		}
	}
	var resolvedG, resolvedH []any
	for _, row := range r.Tables["calls"] {
		if callerG[row[6]] {
			resolvedG = append(resolvedG, row[7])
		}
		if callerH[row[6]] {
			resolvedH = append(resolvedH, row[7])
		}
	}
	unresolvedG, unresolvedH := 0, 0
	for _, row := range r.Tables["unresolved_calls"] {
		if callerG[row[1]] {
			unresolvedG++
		}
		if callerH[row[1]] {
			unresolvedH++
		}
	}
	switch {
	case len(defined) == 0 || len(callerG) == 0 || len(callerH) == 0:
		t.Errorf("%s/%s: %s defined as %v, g=%v h=%v", m.Lang, m.Form, m.Member, defined, callerG, callerH)
	case len(resolvedG) == 1 && defined[resolvedG[0]] && unresolvedG == 0 && len(resolvedH) == 0 && unresolvedH == 1:
		return true
	case len(resolvedG) == 0 && unresolvedG == 1 && len(resolvedH) == 0 && unresolvedH == 1:
		return false
	default:
		t.Errorf("%s/%s: g resolved=%v unresolved=%d, h resolved=%v unresolved=%d (%s is %v)",
			m.Lang, m.Form, resolvedG, unresolvedG, resolvedH, unresolvedH, m.Member, defined)
	}
	return false
}

// JavaScript and TypeScript files share module names, so an omitted sibling
// could define the same module; the call must not resolve to the one left.
func TestOmittedSiblingModuleLeavesMemberCallsUnresolved(t *testing.T) {
	sibling := map[string]string{".js": ".ts", ".ts": ".js"}
	checked := 0
	for _, m := range grammar.ImportForms {
		if m.Form != "module" {
			continue
		}
		ext := path.Ext(m.Provider)
		other, shared := sibling[ext]
		if !shared || path.Ext(m.Caller) != ext {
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
