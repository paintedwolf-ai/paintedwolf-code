package pythonhttp

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// A reference placed at any declared http_request argument resolves exactly
// when the schema declares that argument a secret slot.
func TestRequestSlotsFollowTheSchemaDeclarations(t *testing.T) {
	schemas, err := toolschema.LoadBundled()
	if err != nil {
		t.Fatalf("load tool schemas: %v", err)
	}
	entry, ok := schemas.Tools["http_request"]
	if !ok || len(entry.Egress) == 0 {
		t.Fatal("http_request schema declares no arguments")
	}
	ref := secretmatch.ReferenceToken("00000000-0000-4000-8000-000000000001")
	slots := 0
	for path, decl := range entry.Egress {
		args := argumentsWithValueAt(strings.Split(path, "."), ref)
		resolved := secretcap.ReferenceUseInSlots(args, requestSlots).Complete
		if resolved != decl.SecretSlot {
			t.Errorf("%s: resolved %v, declared secret slot %v", path, resolved, decl.SecretSlot)
		}
		if decl.SecretSlot {
			slots++
		}
	}
	if slots == 0 || slots != len(requestSlots) {
		t.Fatalf("schema declares %d secret slots, request resolves %d: %v", slots, len(requestSlots), requestSlots)
	}
}

// The schema declarations select exactly the request slots the request
// builder resolved before they were declared.
func TestHTTPSecretSlotsMatchThePreviousRequestSlots(t *testing.T) {
	previous := []string{"headers.[].value", "auth.username", "auth.password", "body_json", "body_form.[].value", "body_text"}
	declared := secretmatch.HTTPSecretSlots()
	slices.Sort(previous)
	slices.Sort(declared)
	if !slices.Equal(declared, previous) {
		t.Fatalf("declared secret slots %v, previous request slots %v", declared, previous)
	}
}

// argumentsWithValueAt builds arguments holding value at path, taking the
// first element for each array segment.
func argumentsWithValueAt(path []string, value any) map[string]any {
	var build func(rest []string) any
	build = func(rest []string) any {
		if len(rest) == 0 {
			return value
		}
		if rest[0] == toolschema.EgressItems {
			return []any{build(rest[1:])}
		}
		return map[string]any{rest[0]: build(rest[1:])}
	}
	args, _ := build(path).(map[string]any)
	return args
}
