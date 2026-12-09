package contribution

import (
	"errors"
	"slices"
	"testing"
)

// Every rule that varies by action kind reads the kind's declared entry.
func TestEveryActionKindRuleReadsItsDeclaredEntry(t *testing.T) {
	treatments := []ResultTreatment{"", "unknown"}
	for _, spec := range actionKindSpecs {
		treatments = append(treatments, spec.DefaultResult)
		treatments = append(treatments, spec.Results...)
	}
	for kind, spec := range actionKindSpecs {
		if spec.Policy == "" || spec.Executor == "" || spec.Invocation == "" || spec.DefaultResult == "" || spec.Icon == "" {
			t.Fatalf("%s declares an empty property: %+v", kind, spec)
		}
		if ProviderPolicyFor(kind) != spec.Policy || ExecutorFor(kind) != spec.Executor ||
			InvocationScopeFor(kind) != spec.Invocation || DefaultResultFor(kind) != spec.DefaultResult ||
			DefaultIconFor(kind) != spec.Icon {
			t.Errorf("%s: accessor disagrees with its entry", kind)
		}
		for _, result := range treatments {
			want := result == "" || slices.Contains(spec.Results, result)
			if got := validateResult(kind, result) == nil; got != want {
				t.Errorf("%s result %q admitted = %v, want %v", kind, result, got, want)
			}
		}
		action := Action{Kind: kind}
		err := validateAction(action, false)
		var authority authorityError
		if refused := errors.As(err, &authority); refused != (spec.Policy == PolicyStockOnly) {
			t.Errorf("%s non-stock authority refusal = %v (err %v)", kind, refused, err)
		}
		withInput := &Operation{Action: action, Input: []InputField{{ID: "instruction", Title: "Instruction", Type: PropertyString}}}
		if !spec.ConsumesInput && validateOperation(withInput, true) == nil {
			t.Errorf("%s does not consume input but operation input was admitted", kind)
		}
		withOutput := &Operation{Action: action, Output: []OutputField{{ID: "value", Title: "Value", Type: PropertyString}}}
		if !spec.ProducesOutput && validateOperation(withOutput, true) == nil {
			t.Errorf("%s produces no output but operation output was admitted", kind)
		}
	}
	if err := validateAction(Action{Kind: "unknown"}, true); err == nil {
		t.Error("unknown action kind admitted")
	}
	if err := validateResult("unknown", ResultEffect); err == nil {
		t.Error("unknown action kind admitted a result")
	}
}
