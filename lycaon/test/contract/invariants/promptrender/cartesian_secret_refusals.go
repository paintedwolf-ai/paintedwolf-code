package promptrender

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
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
		{"line edit", unsafe, map[string]any{}},
		{"read text saved", outside, map[string]any{"secret_place": "found_text", "field": ">"}},
		{"read text given to a program", outside, map[string]any{"secret_place": "found_text", "field": "./deploy"}},
		{"redirect target", outside, map[string]any{"secret_place": "redirect", "field": ">"}},
		{"other command", outside, map[string]any{"secret_place": "builtin_argument", "native_command": "head", "field": "head"}},
		{"cut by printf", opaque, map[string]any{"opaque_operation": "printf %.5s"}},
		{"counted by a command", opaque, map[string]any{"opaque_operation": "wc"}},
		{"matched against a pattern", opaque, map[string]any{"opaque_operation": "pattern"}},
		{"searched by sed", opaque, map[string]any{"opaque_operation": "sed s|a|", "command": "sed"}},
		{"sed writes it to a file", outside, map[string]any{"secret_place": "replacement", "command": "sed", "native_command": "sed", "field": "w"}},
		{"sed writes a variable to a file", outside, map[string]any{"secret_place": "replacement", "command": "sed", "native_command": "sed", "field": "w", "secret_variable": "TOKEN"}},
		{"length", opaque, map[string]any{"opaque_operation": "length", "secret_variable": "TOKEN"}},
	}
	for _, tables := range [][]string{nil, {"notes"}, {"notes", "shared_findings"}} {
		for _, variable := range []string{"", "TOKEN"} {
			data := map[string]any{"secret_in_sql": true, "secret_row_tables": tables, "command": "sqlite3", "database_query": true}
			if variable != "" {
				data["secret_variable"] = variable
			}
			out = append(out, secretRefusal{fmt.Sprintf("in SQL beside %d tables %s", len(tables), variable), opaque, data})
		}
	}
	compared := map[string]any{"surface": string(secretmatch.SurfaceComparison), "rule_id": secretmatch.ManagedRuleID, "shape": "Protected value", "host": "this command"}
	guided := maps.Clone(compared)
	guided["user_guidance"] = "Use the staging password."
	out = append(out, secretRefusal{"comparison declined", policycode.OutboundSecretDenied, compared},
		secretRefusal{"comparison declined with guidance", policycode.OutboundSecretDenied, guided})
	for _, stage := range []string{secretmatch.FaultStageRaise, secretmatch.FaultStageHeldUnreleased, secretmatch.FaultStageVaultLocked} {
		failed := maps.Clone(compared)
		failed["fault_stage"] = stage
		out = append(out, secretRefusal{"comparison not asked at " + stage, policycode.OutboundSecretScreenFailed, failed})
	}
	for _, command := range []string{"yq", "jq"} {
		out = append(out, expressionRefusals(command)...)
	}
	return out
}

func expressionRefusals(command string) []secretRefusal {
	var out []secretRefusal
	for _, expression := range []string{".[0:4]", `test("^a")`, `$TOKEN > "m"`} {
		out = append(out, secretRefusal{command + " reads " + expression, policycode.SecretValueOpaque, map[string]any{"command": command, "native_command": command, "secret_expression": expression, "secret_variable": "TOKEN"}})
	}
	for _, problem := range []string{"", "defines", "key", "encoding", "structure", "unused"} {
		for _, variable := range []string{"", "TOKEN"} {
			data := map[string]any{"command": command, "native_command": command, "secret_expression": "length"}
			if problem != "" {
				data["secret_expression_"+problem] = true
			}
			if variable != "" {
				data["secret_variable"] = variable
			}
			out = append(out, secretRefusal{command + " expression " + problem + " " + variable, policycode.SecretValueOpaque, data})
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
		runsPrograms := cell.Reach.Program("[")
		for r, refusal := range refusals {
			if refusal.data["secret_in_sql"] != true && !runsPrograms {
				continue
			}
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
			if len(faultsOf[i]) > r && faultsOf[i][r] != nil {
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
