package tools

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/toolschema"
)

// ValidateFunctionParametersRoot checks the function-parameters object after
// ProjectProviderToolMeta.
func ValidateFunctionParametersRoot(schema map[string]any) error {
	if schema == nil {
		return fmt.Errorf("function parameters schema is nil")
	}
	typ, _ := schema["type"].(string)
	if typ != "object" {
		return fmt.Errorf("function parameters type %q, want object", typ)
	}
	for _, key := range toolschema.FunctionParametersRootForbiddenKeys() {
		if _, has := schema[key]; has {
			return fmt.Errorf("function parameters root must not have %s", key)
		}
	}
	return nil
}
