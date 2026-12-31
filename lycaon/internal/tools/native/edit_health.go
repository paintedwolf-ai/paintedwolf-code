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
	return syntaxRejection(tool, path, !beforeExists, after, change)
}

// checkProgramSource holds a file that a program wrote to the syntax check of
// every other write. A saved version that cannot be read as text is still not a
// new file: then the written text has to be sound by itself.
func checkProgramSource(ctx context.Context, tool, path string, before agentFileEvidence, after []byte) error {
	afterText, ok := DecodeEditableText(after)
	if !ok {
		return nil
	}
	var err error
	if !before.exists {
		err = rejectIfSyntaxUnhealthy(ctx, tool, path, nil, afterText)
	} else if beforeText, ok := before.text(); ok {
		err = rejectIfSyntaxUnhealthy(ctx, tool, path, &beforeText, afterText)
	} else {
		err = syntaxRejection(tool, path, false, afterText, syntaxhealth.EvaluateFinal(ctx, path, []byte(afterText)))
	}
	return changeRefused(err)
}

func changeRefused(err error) error {
	if err == nil {
		return nil
	}
	return &toolrejection.ChangeRefused{Err: err}
}

func syntaxRejection(tool, path string, newPath bool, after string, change syntaxhealth.Change) error {
	if change.Transition == syntaxhealth.TransitionAllowed {
		return nil
	}
	data := syntaxRejectData(tool, path, after, change)
	data["mutation_new_path"] = newPath
	switch change.Transition {
	case syntaxhealth.TransitionNewFileBroken, syntaxhealth.TransitionBrokeClean, syntaxhealth.TransitionFinalBroken:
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
