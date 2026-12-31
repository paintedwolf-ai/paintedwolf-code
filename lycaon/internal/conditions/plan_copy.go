package conditions

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/blueprintfile"
	"github.com/lycaon/lycaon/internal/pongoplain"
)

// planCopyValues are what a plan must carry, as evaluation reads it, and the
// path of the plan the run is bound to, empty without one.
func planCopyValues(blueprintPath string) map[string]any {
	return map[string]any{
		"required_stub_labels": strings.Join(PlanStubRequiredLabels(), ", "),
		"blueprint_path":       blueprintfile.BoundBlueprintRelPath(blueprintPath),
	}
}

// ValidatePlanCopy refuses a template that does not compile or names a value
// planCopyValues does not hold.
func ValidatePlanCopy(text string) error {
	if text == "" {
		return nil
	}
	if _, err := pongoplain.Compile(text); err != nil {
		return err
	}
	values := planCopyValues("")
	for _, ref := range pongoplain.VariableReferences(text) {
		if _, ok := values[ref]; !ok {
			return fmt.Errorf("copy names unknown host value %q", ref)
		}
	}
	return nil
}

// RenderPlanCopy fills plan copy with planCopyValues.
func RenderPlanCopy(ctx context.Context, text, blueprintPath string) (string, error) {
	tpl, err := pongoplain.Compile(text)
	if err != nil {
		return "", err
	}
	return pongoplain.Execute(ctx, tpl, planCopyValues(blueprintPath))
}
