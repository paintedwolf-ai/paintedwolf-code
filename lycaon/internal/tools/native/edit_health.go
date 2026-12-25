package native

import (
	"context"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func rejectIfSyntaxUnhealthy(ctx context.Context, tool, path string, before *string, after string) error {
	var beforeBytes []byte
	beforeExists := before != nil
	if before != nil {
		beforeBytes = []byte(*before)
	}
	change := syntaxhealth.Evaluate(ctx, path, beforeBytes, beforeExists, []byte(after))
	if change.Transition == syntaxhealth.TransitionAllowed {
		return nil
	}
	data := syntaxRejectData(tool, path, after, change)
	data["mutation_new_path"] = !beforeExists
	switch change.Transition {
	case syntaxhealth.TransitionNewFileBroken, syntaxhealth.TransitionBrokeClean:
		return &toolrejection.ToolReject{Code: policycode.MutationBrokeParse, Data: data}
	case syntaxhealth.TransitionRepairRegressed:
		return &toolrejection.ToolReject{Code: policycode.MutationRepairNotImproved, Data: data}
	case syntaxhealth.TransitionParseIncomplete:
		return &toolrejection.ToolReject{Code: policycode.MutationParseIncomplete, Data: data}
	default:
		return &toolrejection.ToolReject{Code: policycode.MutationParseFailed, Data: data}
	}
}

func syntaxRejectData(tool, path, after string, change syntaxhealth.Change) map[string]any {
	data := change.FeedbackFacts("candidate")
	data["tool"], data["path"] = tool, path
	if lines := change.After.PythonIndentLines(after); len(lines) != 0 {
		data["python_indent_lines"] = lines
	}

	return data
}
