package toolcontract

import "testing"

func TestToolPropertyBindingsAreCompleteAndDistinct(t *testing.T) {
	t.Parallel()
	bindings := ToolPropertyBindings()
	if len(bindings) == 0 {
		t.Fatal("ToolPropertyBindings returned empty slice")
	}
	seenProp := make(map[string]bool, len(bindings))
	seenFact := make(map[string]bool, len(bindings))
	for _, b := range bindings {
		if b.Property == "" || b.FactName == "" || b.SourceSymbol == "" || b.Read == nil {
			t.Fatalf("incomplete binding descriptor: %+v", b)
		}
		if seenProp[b.Property] {
			t.Fatalf("duplicate tool_property key %q", b.Property)
		}
		seenProp[b.Property] = true
		if seenFact[b.FactName] {
			t.Fatalf("duplicate OAR fact name %q", b.FactName)
		}
		seenFact[b.FactName] = true
		got, ok := ToolPropertyBindingByKey(b.Property)
		if !ok || got.FactName != b.FactName {
			t.Fatalf("ToolPropertyBindingByKey(%q) = %+v, %v", b.Property, got, ok)
		}
	}
	if _, ok := ToolPropertyBindingByKey("nonexistent_property"); ok {
		t.Fatal("ToolPropertyBindingByKey accepted unknown property")
	}
}
