package oar

import (
	"testing"

	"github.com/lycaon/lycaon/internal/oarcopy/oarcopytest"
	"github.com/lycaon/lycaon/internal/oarcore"
)

// An executable fact keeps a published text type; its grammar is a host
// attribute that never changes the standard's vocabulary.
func TestExecutableFactsAreDeclaredHostText(t *testing.T) {
	declared := map[string]factDecl{}
	for _, decl := range append(append([]factDecl(nil), factDecls...), occurrenceFactDecls...) {
		declared[decl.name] = decl
	}
	for name, grammar := range oarcopytest.ExecutableFacts() {
		decl, ok := declared[name]
		if !ok {
			t.Errorf("executable fact %s (%s) is not declared", name, grammar)
			continue
		}
		if decl.tier != FactTierHost || (decl.typ != oarcore.TypeString && decl.typ != oarcore.TypeListString) {
			t.Errorf("executable fact %s is declared %s %s, want host string or list<string>", name, decl.tier, decl.typ)
		}
	}
}
