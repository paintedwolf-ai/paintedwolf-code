package oar

import (
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcore"
)

// catalogueFacts is the closed set of fact and function names a rule may
// reference, keyed by the published name: bare for core and profile facts,
// paintedwolf.<fact> for host facts ([OAR-FACT-15]). declaredFactTypes and
// declaredFactProfiles key facts the same way. All derive from factDecls.
var (
	catalogueFacts       = buildCatalogueFacts()
	declaredFactTypes    = buildDeclaredFacts(func(d factDecl) string { return factTypeString(d.typ) })
	declaredFactProfiles = buildDeclaredFacts(func(d factDecl) string { return d.profile })
	bareFactTiers        = buildFactTiers()
)

// requireDeclaredProvider refuses a provider keyed by anything but a declared
// fact's published name; Ensure looks providers up by that name only.
func requireDeclaredProvider(name string) {
	if _, ok := declaredFactTypes[name]; !ok {
		panic(fmt.Sprintf("[OAR-FACT-15] fact provider names %q, which is not a declared fact", name))
	}
}

func buildCatalogueFacts() map[string]struct{} {
	out := make(map[string]struct{}, len(factDecls)+len(observationFns))
	for _, d := range factDecls {
		out[publishedName(d.name, d.tier)] = struct{}{}
	}
	for _, f := range observationFns {
		out[publishedName(f.name, f.tier)] = struct{}{}
	}
	return out
}

func buildDeclaredFacts(value func(factDecl) string) map[string]string {
	out := make(map[string]string, len(factDecls))
	for _, d := range factDecls {
		out[publishedName(d.name, d.tier)] = value(d)
	}
	return out
}

// FactsReferenced returns catalogue fact names appearing in when / flow text.
func FactsReferenced(when string, flow []string) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(name string) {
		if _, ok := catalogueFacts[name]; !ok {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	scanIdents(when, add)
	for _, step := range flow {
		scanIdents(step, add)
	}
	// Counter facts always needed when on_fire may run — callers add separately.
	return out
}

// RuleFactsReferenced returns every runtime fact reference ([OAR-FACT-9]).
func RuleFactsReferenced(r *Rule) []string {
	if r == nil {
		return nil
	}
	if r.document != nil {
		names := make([]string, 0, len(r.document.Refs))
		for name := range r.document.Refs {
			names = append(names, name)
		}
		sort.Strings(names)
		return names
	}
	seen := map[string]bool{}
	var out []string
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			return
		}
		if _, ok := catalogueFacts[name]; !ok {
			if !DeclaresCopyFact(name) {
				return
			}
		}
		seen[name] = true
		out = append(out, name)
	}
	for _, name := range FactsReferenced(r.When, r.Flow) {
		add(name)
	}
	if len(r.Selector) > 0 {
		add("tool")
	}
	for _, name := range copyRefs(r.Copy) {
		add(name)
	}
	if len(r.OnFire) > 0 {
		add("fire_count")
		add("breaker_count")
	}
	return out
}

func scanIdents(expr string, add func(string)) {
	if strings.TrimSpace(expr) == "" {
		return
	}
	names, err := oarcore.ConditionReferences(expr)
	if err != nil {
		return
	}
	for _, name := range names {
		add(name)
	}
}

// AssembleFacts runs registered providers for the named facts (lazy).
// Cheap structural facts on gc are assumed already set by the caller.
func AssembleFacts(gc *GuardContext, names []string) error {
	if gc == nil {
		return nil
	}
	for _, name := range names {
		if err := gc.Ensure(name); err != nil {
			return err
		}
	}
	return nil
}
