package toolschema

import "fmt"

// ValidateFunctionParametersRoot checks the function-parameters object after
// the provider projection.
func ValidateFunctionParametersRoot(schema map[string]any) error {
	if schema == nil {
		return fmt.Errorf("function parameters schema is nil")
	}
	typ, _ := schema["type"].(string)
	if typ != "object" {
		return fmt.Errorf("function parameters type %q, want object", typ)
	}
	for _, key := range FunctionParametersRootForbiddenKeys() {
		if _, has := schema[key]; has {
			return fmt.Errorf("function parameters root must not have %s", key)
		}
	}
	return nil
}
