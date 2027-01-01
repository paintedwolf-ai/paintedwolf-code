package spawn

import (
	"testing"
)

func TestAmbientAllowedAgentsCopy(t *testing.T) {
	a := AmbientAllowedAgents()
	b := AmbientAllowedAgents()
	if len(a) == 0 {
		t.Fatal("expected non-empty allowlist from YAML")
	}
	a[0] = "mutated"
	if b[0] == "mutated" {
		t.Fatal("AmbientAllowedAgents must return a copy")
	}
}
