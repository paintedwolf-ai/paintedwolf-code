package gate

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// Every gate and cited fact in the catalog drives decisions exactly as
// declared: reuse, quiet, and exact-action quiet keying.
func TestDecisionsFollowDeclaredReuse(t *testing.T) {
	for _, g := range api.AllApprovalGateValues() {
		entry, ok := reuseCatalog.gates[g]
		if !ok {
			t.Fatalf("%s undeclared", g)
		}
		d := &Decision{Primary: g}
		if got := d.Reuse(); got.Shape != entry.reuse.Shape || got.Scope != entry.reuse.Scope {
			t.Fatalf("%s: reuse = %+v want %+v", g, got, entry.reuse)
		}
		if d.OffersQuiet() != (entry.quiet != QuietNone) {
			t.Fatalf("%s: OffersQuiet = %v, declared quiet %q", g, d.OffersQuiet(), entry.quiet)
		}
		if ExactActionQuiet(g) != (entry.quiet == QuietExactAction) {
			t.Fatalf("%s: ExactActionQuiet disagrees with declared quiet %q", g, entry.quiet)
		}
		for key, fact := range reuseCatalog.facts {
			cited := &Decision{Primary: g, Cited: []Fact{{Key: key}}}
			got := cited.Reuse()
			if !fact.reuse.Offered() || !entry.reuse.Offered() {
				if got.Offered() {
					t.Fatalf("%s citing %s: reuse %+v offered", g, key, got)
				}
				continue
			}
			if scopeRank(got.Scope) > scopeRank(fact.reuse.Scope) || scopeRank(got.Scope) > scopeRank(entry.reuse.Scope) {
				t.Fatalf("%s citing %s: scope %q wider than declared", g, key, got.Scope)
			}
			if cited.OffersQuiet() != (fact.quiet != QuietNone && entry.quiet != QuietNone) {
				t.Fatalf("%s citing %s: OffersQuiet = %v", g, key, cited.OffersQuiet())
			}
		}
	}
}

func TestReuseCatalogRefusesUndeclaredValues(t *testing.T) {
	for _, g := range api.AllApprovalGateValues() {
		var b strings.Builder
		b.WriteString("gates:\n")
		for _, other := range api.AllApprovalGateValues() {
			if other != g {
				b.WriteString("  " + string(other) + ": {shape: predicate, scope: project, quiet: reason}\n")
			}
		}
		if _, err := loadReuseCatalog([]byte(b.String())); err == nil {
			t.Fatalf("catalog without %s loaded", g)
		}
	}
	full := func(row string) []byte {
		var b strings.Builder
		b.WriteString("gates:\n")
		for _, g := range api.AllApprovalGateValues() {
			b.WriteString("  " + string(g) + ": " + row + "\n")
		}
		return []byte(b.String())
	}
	if _, err := loadReuseCatalog(full("{shape: predicate, scope: project, quiet: reason}")); err != nil {
		t.Fatalf("well-formed catalog refused: %v", err)
	}
	for _, row := range []string{
		"{shape: lease, scope: project, quiet: reason}",
		"{shape: predicate, scope: forever, quiet: reason}",
		"{shape: predicate, scope: project, quiet: always}",
		"{shape: none, scope: project, quiet: reason}",
		"{shape: predicate, scope: project, quiet: reason, ttl: 1}",
	} {
		if _, err := loadReuseCatalog(full(row)); err == nil {
			t.Fatalf("row %s loaded", row)
		}
	}
	unknownGate := append(full("{shape: predicate, scope: project, quiet: reason}"), []byte("  not_a_gate: {shape: none, quiet: none}\n")...)
	if _, err := loadReuseCatalog(unknownGate); err == nil {
		t.Fatal("unknown gate loaded")
	}
	unknownFact := append(full("{shape: predicate, scope: project, quiet: reason}"), []byte("facts:\n  not.a.fact: {shape: none, quiet: none}\n")...)
	if _, err := loadReuseCatalog(unknownFact); err == nil {
		t.Fatal("unknown fact loaded")
	}
}
