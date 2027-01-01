package promptrender

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// secretRefusal is one state in which command refuses a secret.
type secretRefusal struct {
	name string
	code policycode.Code
	data map[string]any
}

func secretRefusals() []secretRefusal {
	unsafe, outside, opaque := policycode.SecretReferenceValueUnsafe, policycode.SecretReferenceOutsideSink, policycode.SecretValueOpaque
	out := []secretRefusal{
		{"zero byte", unsafe, map[string]any{"secret_value_null": true}},
		{"after an open line", unsafe, map[string]any{"secret_after_open_line": true}},
		{"beside other text", unsafe, map[string]any{"secret_line": 2, "secret_line_text": "KEY=<reference>"}},
		{"beside a long text", unsafe, map[string]any{"secret_line": 2}},
		{"line edit", unsafe, map[string]any{"secret_line_edit": true}},
		{"here-document", outside, map[string]any{"secret_place": "here_document", "field": "<<"}},
		{"reference through a variable", outside, map[string]any{"secret_place": "found_text", "field": "<<", "secret_text_part": "$FOUND"}},
		{"reference from read text", outside, map[string]any{"secret_place": "found_text", "field": "<<"}},
		{"echo outside a file", outside, map[string]any{"secret_place": "builtin_argument", "native_command": "echo", "field": "echo"}},
		{"printf outside a file", outside, map[string]any{"secret_place": "builtin_argument", "native_command": "printf", "field": "printf"}},
		{"other command", outside, map[string]any{"secret_place": "builtin_argument", "native_command": "wc", "field": "wc"}},
		{"cut by printf", opaque, map[string]any{"opaque_operation": "printf %.5s"}},
	}
	for _, expression := range []string{".[0:4]", `test("^a")`, `$TOKEN > "m"`} {
		out = append(out, secretRefusal{"yq reads " + expression, opaque, map[string]any{"command": "yq", "secret_expression": expression, "secret_variable": "TOKEN"}})
	}
	for _, problem := range []string{"", "defines", "key", "encoding", "structure", "unused"} {
		for _, variable := range []string{"", "TOKEN"} {
			data := map[string]any{"command": "yq", "secret_expression": "length"}
			if problem != "" {
				data["secret_expression_"+problem] = true
			}
			if variable != "" {
				data["secret_variable"] = variable
			}
			out = append(out, secretRefusal{"yq expression " + problem + " " + variable, opaque, data})
		}
	}
	return out
}

// runSecretRefusals delivers every state to every recipient that can call
// command. A form is named only to a reader whose command accepts it.
func runSecretRefusals(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	refusals := secretRefusals()
	faultsOf := make([][]error, len(cells))
	err := runCellSweeps(ctx, cells, sum, func(ctx context.Context, i int, cell oarproducers.AuthCell, part *CartesianSummary) error {
		if cell.Reach.Status("command") != toolreach.Callable {
			return nil
		}
		faultsOf[i] = make([]error, len(refusals))
		for r, refusal := range refusals {
			faultsOf[i][r] = deliverSecretRefusal(ctx, s, h, cell, refusal, part)
		}
		return nil
	})
	if err != nil {
		return err
	}
	var faults []error
	called := false
	for r := range refusals {
		for i := range cells {
			called = called || faultsOf[i] != nil
			if faultsOf[i] != nil && faultsOf[i][r] != nil {
				faults = append(faults, faultsOf[i][r])
				break
			}
		}
	}
	if !called {
		faults = append(faults, errors.New("no cell can call command"))
	}
	return errors.Join(faults...)
}

func deliverSecretRefusal(ctx context.Context, s *Stock, h *oarproducers.Harness, cell oarproducers.AuthCell, refusal secretRefusal, sum *CartesianSummary) error {
	label := fmt.Sprintf("secret/%s/%s/%s", refusal.code, refusal.name, cell.Label)
	obs := h.ObserveRejectedTool(ctx, cell, "command", nil, &toolrejection.ToolReject{Code: refusal.code, Data: refusal.data})
	if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Code != refusal.code.String() || obs.Historical == "" {
		return fmt.Errorf("%s: the refusal lost its text: %+v", label, obs)
	}
	for _, form := range []struct {
		text  string
		words []string
	}{
		{"cat > FILE", []string{"tee", "FILE"}},
		{">> FILE", []string{"tee", "FILE"}},
		{"yq -i", []string{"yq", "-i", ".", "FILE"}},
	} {
		if strings.Contains(obs.Body, form.text) && !cell.Reach.ProgramInvocation(ctx, form.words...) {
			return fmt.Errorf("%s: the refusal names %q to a reader whose command refuses it: %s", label, form.text, obs.Body)
		}
	}
	sum.Violations = append(sum.Violations, EvaluateDeliveredRefusalForTest(s, label, obs, cell.Auth, cell.Mode, cell.Posture, nil)...)
	return nil
}
