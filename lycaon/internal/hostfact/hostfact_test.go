package hostfact

import (
	"slices"
	"testing"
)

func TestCloneValueDeepCopiesMutableTypes(t *testing.T) {
	t.Parallel()

	empty := []string{}
	clonedEmpty, ok := CloneValue(empty).([]string)
	if !ok || clonedEmpty == nil || len(clonedEmpty) != 0 {
		t.Fatalf("CloneValue([]string{}) = %#v", clonedEmpty)
	}
	var nilSlice []string
	clonedNil, ok := CloneValue(nilSlice).([]string)
	if !ok || clonedNil != nil {
		t.Fatalf("CloneValue(nil []string) = %#v", clonedNil)
	}

	strs := []string{"alpha", "beta"}
	clonedStrs, ok := CloneValue(strs).([]string)
	if !ok || !slices.Equal(clonedStrs, strs) {
		t.Fatalf("CloneValue([]string) = %#v, want %#v", clonedStrs, strs)
	}
	strs[0] = "mutated"
	if clonedStrs[0] != "alpha" {
		t.Fatalf("cloned []string aliased caller slice: got %q", clonedStrs[0])
	}

	var nilAny []any
	if got, ok := CloneValue(nilAny).([]any); !ok || got != nil {
		t.Fatalf("CloneValue(nil []any) = %#v, want nil []any", got)
	}
	nestedAny := []any{map[string]any{"k": []string{"v1"}}, "plain"}
	clonedAny, ok := CloneValue(nestedAny).([]any)
	if !ok || len(clonedAny) != 2 {
		t.Fatalf("CloneValue([]any) = %#v", clonedAny)
	}
	nestedAny[0].(map[string]any)["k"].([]string)[0] = "changed"
	if got := clonedAny[0].(map[string]any)["k"].([]string)[0]; got != "v1" {
		t.Fatalf("cloned []any aliased nested slice: got %q, want v1", got)
	}

	var nilMapSlice []map[string]any
	if got, ok := CloneValue(nilMapSlice).([]map[string]any); !ok || got != nil {
		t.Fatalf("CloneValue(nil []map[string]any) = %#v, want nil", got)
	}
	mapSlice := []map[string]any{{"a": []string{"x"}}}
	clonedMapSlice, ok := CloneValue(mapSlice).([]map[string]any)
	if !ok || len(clonedMapSlice) != 1 {
		t.Fatalf("CloneValue([]map[string]any) = %#v", clonedMapSlice)
	}
	mapSlice[0]["a"].([]string)[0] = "y"
	if got := clonedMapSlice[0]["a"].([]string)[0]; got != "x" {
		t.Fatalf("cloned []map[string]any aliased nested slice: got %q, want x", got)
	}

	var nilMap map[string]any
	if got, ok := CloneValue(nilMap).(map[string]any); !ok || got != nil {
		t.Fatalf("CloneValue(nil map[string]any) = %#v, want nil", got)
	}
	srcMap := map[string]any{"nested": map[string]bool{"ok": true}}
	clonedMap, ok := CloneValue(srcMap).(map[string]any)
	if !ok {
		t.Fatalf("CloneValue(map[string]any) = %#v", clonedMap)
	}
	srcMap["nested"].(map[string]bool)["ok"] = false
	if !clonedMap["nested"].(map[string]bool)["ok"] {
		t.Fatal("cloned map[string]any aliased nested map[string]bool")
	}

	var nilBoolMap map[string]bool
	if got, ok := CloneValue(nilBoolMap).(map[string]bool); !ok || got != nil {
		t.Fatalf("CloneValue(nil map[string]bool) = %#v, want nil", got)
	}
	boolMap := map[string]bool{RoleCoordinator: true}
	clonedBoolMap, ok := CloneValue(boolMap).(map[string]bool)
	if !ok || !clonedBoolMap[RoleCoordinator] {
		t.Fatalf("CloneValue(map[string]bool) = %#v", clonedBoolMap)
	}
	boolMap[RoleCoordinator] = false
	if !clonedBoolMap[RoleCoordinator] {
		t.Fatal("cloned map[string]bool aliased caller map")
	}

	if got := CloneValue(42); got != 42 {
		t.Fatalf("CloneValue(42) = %#v, want 42", got)
	}
}

func TestCloneValueDeepCopiesMutableTypes(t *testing.T) {
	t.Parallel()

	strs := []string{"alpha", "beta"}
	clonedStrs, ok := CloneValue(strs).([]string)
	if !ok || !slices.Equal(clonedStrs, strs) {
		t.Fatalf("CloneValue([]string) = %#v, want %#v", clonedStrs, strs)
	}
	strs[0] = "mutated"
	if clonedStrs[0] != "alpha" {
		t.Fatalf("cloned []string aliased caller slice: got %q", clonedStrs[0])
	}

	var nilAny []any
	if got, ok := CloneValue(nilAny).([]any); !ok || got != nil {
		t.Fatalf("CloneValue(nil []any) = %#v, want nil []any", got)
	}
	nestedAny := []any{map[string]any{"k": []string{"v1"}}, "plain"}
	clonedAny, ok := CloneValue(nestedAny).([]any)
	if !ok || len(clonedAny) != 2 {
		t.Fatalf("CloneValue([]any) = %#v", clonedAny)
	}
	nestedAny[0].(map[string]any)["k"].([]string)[0] = "changed"
	if got := clonedAny[0].(map[string]any)["k"].([]string)[0]; got != "v1" {
		t.Fatalf("cloned []any aliased nested slice: got %q, want v1", got)
	}

	var nilMapSlice []map[string]any
	if got, ok := CloneValue(nilMapSlice).([]map[string]any); !ok || got != nil {
		t.Fatalf("CloneValue(nil []map[string]any) = %#v, want nil", got)
	}
	mapSlice := []map[string]any{{"a": []string{"x"}}}
	clonedMapSlice, ok := CloneValue(mapSlice).([]map[string]any)
	if !ok || len(clonedMapSlice) != 1 {
		t.Fatalf("CloneValue([]map[string]any) = %#v", clonedMapSlice)
	}
	mapSlice[0]["a"].([]string)[0] = "y"
	if got := clonedMapSlice[0]["a"].([]string)[0]; got != "x" {
		t.Fatalf("cloned []map[string]any aliased nested slice: got %q, want x", got)
	}

	var nilMap map[string]any
	if got, ok := CloneValue(nilMap).(map[string]any); !ok || got != nil {
		t.Fatalf("CloneValue(nil map[string]any) = %#v, want nil", got)
	}
	srcMap := map[string]any{"nested": map[string]bool{"ok": true}}
	clonedMap, ok := CloneValue(srcMap).(map[string]any)
	if !ok {
		t.Fatalf("CloneValue(map[string]any) = %#v", clonedMap)
	}
	srcMap["nested"].(map[string]bool)["ok"] = false
	if !clonedMap["nested"].(map[string]bool)["ok"] {
		t.Fatal("cloned map[string]any aliased nested map[string]bool")
	}

	var nilBoolMap map[string]bool
	if got, ok := CloneValue(nilBoolMap).(map[string]bool); !ok || got != nil {
		t.Fatalf("CloneValue(nil map[string]bool) = %#v, want nil", got)
	}
	boolMap := map[string]bool{RoleCoordinator: true}
	clonedBoolMap, ok := CloneValue(boolMap).(map[string]bool)
	if !ok || !clonedBoolMap[RoleCoordinator] {
		t.Fatalf("CloneValue(map[string]bool) = %#v", clonedBoolMap)
	}
	boolMap[RoleCoordinator] = false
	if !clonedBoolMap[RoleCoordinator] {
		t.Fatal("cloned map[string]bool aliased caller map")
	}

	if got := CloneValue(42); got != 42 {
		t.Fatalf("CloneValue(42) = %#v, want 42", got)
	}
}
