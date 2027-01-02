package invocation

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// readActivityInput decodes an execution's presentation fields. display, when
// set, renders recorded host paths as workspace paths.
func readActivityInput(ctx context.Context, tx *sql.Tx, receipt api.CommandExecutionReceipt, declared activityDeclarations, display func(string) string) (activityInput, error) {
	input := activityInput{receipt: receipt}
	var body []byte
	var digest string
	err := tx.QueryRowContext(ctx, `SELECT e.operation_id,e.scope_json,s.detail_ref,n.start_byte,n.end_byte,
 COALESCE(o.inline_digest,''),o.inline_body,COALESCE(parent.operation_id=?,0)
 FROM invocation_program_executions e
 JOIN invocation_program_nodes n ON n.program_id=e.program_id AND n.node_id=e.node_id
 JOIN invocation_program_sources s ON s.program_id=n.program_id AND s.source_unit_id=n.source_unit_id
 LEFT JOIN invocation_program_executions parent ON parent.program_id=e.program_id AND parent.id=e.parent_execution_id
 LEFT JOIN invocation_program_outputs o ON o.program_id=e.program_id AND o.reference=CASE WHEN e.reviewed_arguments_ref<>'' THEN e.reviewed_arguments_ref ELSE e.arguments_ref END
 WHERE e.program_id=? AND e.id=?`, toolcontract.ProgramConstructOperation(toolcontract.ConstructPipeline), receipt.ProgramID, receipt.ID).Scan(&input.operation, &input.scope, &input.span.SourceRef, &input.span.StartByte, &input.span.EndByte, &digest, &body, &input.pipeline)
	if err != nil {
		return input, err
	}
	if len(body) > 0 {
		arguments, err := activityArguments(ctx, body, digest, declared, input)
		if err != nil {
			return input, err
		}
		input.arguments = arguments
	}
	if path, ok := redirectDisplayPath(receipt); ok {
		if input.arguments == nil {
			input.arguments = map[string]any{}
		}
		toolcontract.CommandPaths{Reads: []string{}, Writes: []string{boundedActivityText(path)}}.Put(input.arguments)
	}
	if display != nil && input.arguments != nil {
		displayActivityPaths(input.arguments, display)
	}
	return input, err
}

// displayActivityPaths rewrites the path fields subjects read. Reviewed inputs
// keep resolved host paths; activities show workspace paths.
func displayActivityPaths(arguments map[string]any, display func(string) string) {
	if path, ok := arguments["path"].(string); ok {
		arguments["path"] = display(path)
	}
	toolcontract.MapCommandPaths(arguments, display)
}

// activityRedirect reports whether an execution is an output redirect.
func activityRedirect(input activityInput) bool {
	_, ok := redirectDisplayPath(input.receipt)
	return ok
}

// redirectDisplayPath is the workspace path an output redirect wrote. Its
// reviewed inputs hold the resolved path; the host records its command as the
// bound operator and the operator followed by the display path.
func redirectDisplayPath(receipt api.CommandExecutionReceipt) (string, bool) {
	if receipt.EffectMode != toolcontract.PublicationEffectMode || !toolcontract.OutputRedirectOperator(receipt.NativeCommand) {
		return "", false
	}
	path, ok := strings.CutPrefix(receipt.Command, receipt.NativeCommand+" ")
	return path, ok && path != ""
}

type activityReadBudget struct{ used int64 }

func (b *activityReadBudget) ReserveProgramState(ctx context.Context, n int64) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if n < 0 || n > 16<<20 || b.used+n > 16<<20 {
		return nil, fmt.Errorf("activity input exceeds read budget")
	}
	b.used += n
	return func() { b.used -= n }, nil
}

func activityArguments(ctx context.Context, body []byte, digest string, declared activityDeclarations, input activityInput) (map[string]any, error) {
	budget := &activityReadBudget{}
	value, release, err := toolcontract.RestoreReviewedOperationInputs(ctx, budget, toolcontract.LosslessOperationArgumentsV1, digest, string(body))
	if err != nil {
		return nil, err
	}
	defer release()
	arguments, releaseArguments, err := value.Arguments(ctx, budget)
	if err != nil {
		return nil, err
	}
	defer releaseArguments()
	// Keep only bounded presentation fields after releasing the inspection value.
	result := map[string]any{}
	project := func(name string) {
		if value := stringArgument(arguments, name); value != "" {
			result[name] = boundedActivityText(value)
		}
	}
	for _, name := range activityArgumentNames {
		project(name)
	}
	boundPaths, _ := toolcontract.CommandPathsFrom(arguments)
	boundSlice := func(paths []string) []string {
		if len(paths) > 16 {
			paths = paths[:16]
		}
		out := make([]string, 0, len(paths))
		for _, path := range paths {
			out = append(out, boundedActivityText(path))
		}
		return out
	}
	toolcontract.CommandPaths{
		Reads:  boundSlice(boundPaths.Reads),
		Writes: boundSlice(boundPaths.Writes),
	}.Put(result)
	// Path presence participates in entry selection.
	input.arguments = result
	subject := activityPresentationWith(declared, input).subject
	if subject.Argument != "" {
		project(subject.Argument)
		if subject.Fallback != "" {
			project(subject.Fallback)
		}
	}
	haveQuery := false
	options, _ := arguments["options"].([]any)
	for _, raw := range options {
		option, _ := raw.(map[string]any)
		if subject.Argument != "" && optionFlag(option, "--"+subject.Argument) {
			if value := optionValue(option); value != "" {
				result[subject.Argument] = boundedActivityText(value)
			}
		}
		role := stringArgument(option, "value_role")
		if haveQuery || !toolcontract.CommandValueRole(role).Subject {
			continue
		}
		values, _ := option["values"].([]any)
		if len(values) > 0 {
			if value, ok := values[0].(string); ok {
				result["query"] = boundedActivityText(value)
				haveQuery = true
			}
		}
	}
	return result, nil
}

// activityArgumentNames are the arguments activity rows present: their
// subjects, process target and directory.
var activityArgumentNames = []string{"command", "executable", "cwd", "path", "pattern", "query", "url", "message", toolcontract.DatabaseArgument}

// optionFlag reports whether the restored option spells flag, by spellings or name.
func optionFlag(option map[string]any, flag string) bool {
	if spellings, ok := option["spellings"].([]any); ok {
		for _, raw := range spellings {
			if spelling, _ := raw.(string); spelling == flag {
				return true
			}
		}
	}
	return stringArgument(option, "name") == flag
}

func optionValue(option map[string]any) string {
	values, _ := option["values"].([]any)
	if len(values) == 0 {
		return ""
	}
	value, _ := values[0].(string)
	return value
}
