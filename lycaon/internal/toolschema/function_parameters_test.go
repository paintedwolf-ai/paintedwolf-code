package toolschema_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/toolschema"
)

func TestValidateFunctionParametersRoot(t *testing.T) {
	if err := toolschema.ValidateFunctionParametersRoot(map[string]any{"type": "object"}); err != nil {
		t.Fatalf("plain object: %v", err)
	}
	if err := toolschema.ValidateFunctionParametersRoot(nil); err == nil {
		t.Fatal("nil schema must fail")
	}
	if err := toolschema.ValidateFunctionParametersRoot(map[string]any{"type": "string"}); err == nil {
		t.Fatal("non-object type must fail")
	}
	for _, key := range []string{"oneOf", "anyOf", "allOf", "enum", "const", "not"} {
		err := toolschema.ValidateFunctionParametersRoot(map[string]any{"type": "object", key: true})
		if err == nil {
			t.Fatalf("%s at root must fail", key)
		}
		if !strings.Contains(err.Error(), key) {
			t.Fatalf("error = %q, want %s", err, key)
		}
	}
}
