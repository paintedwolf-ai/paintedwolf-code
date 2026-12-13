package native

import (
	"context"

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
	return syntaxRejectForChange(tool, path, beforeExists, change)
}

// ValidateSourcePublicationSyntax applies the native edit-health evaluator and
// refusal projection to a proposed source create or content write before
// publication. It retains native parser size, encoding, and unsupported-language
// behavior and never treats an unavailable existing file as a new file.
func ValidateSourcePublicationSyntax(
	ctx context.Context,
	tool, path string,
	beforeAbsent bool,
	beforeRaw []byte,
	beforeAvailable bool,
	afterRaw []byte,
) error {
	afterText, ok := DecodeEditableText(afterRaw)
	if !ok {
		return nil
	}
	if beforeAbsent {
		return rejectIfSyntaxUnhealthy(ctx, tool, path, nil, afterText)
	}
	if beforeAvailable {
		if beforeText, ok := DecodeEditableText(beforeRaw); ok {
			return rejectIfSyntaxUnhealthy(ctx, tool, path, &beforeText, afterText)
		}
	}
	// Existing prior file is unavailable or outside the text codec/budget:
	// evaluate candidate health without treating the path as a new file.
	change := syntaxhealth.EvaluateFinal(ctx, path, []byte(afterText))
	if change.Transition == syntaxhealth.TransitionAllowed {
		return nil
	}
	return syntaxRejectForChange(tool, path, true, change)
}

func syntaxRejectForChange(tool, path string, beforeExists bool, change syntaxhealth.Change) error {
	data := syntaxRejectData(tool, path, change)
	data["mutation_new_path"] = !beforeExists
	switch change.Transition {
	case syntaxhealth.TransitionNewFileBroken, syntaxhealth.TransitionBrokeClean, syntaxhealth.TransitionFinalBroken:
		return &toolrejection.ToolReject{Code: "MUTATION_BROKE_PARSE", Data: data}
	case syntaxhealth.TransitionRepairRegressed:
		return &toolrejection.ToolReject{Code: "MUTATION_REPAIR_NOT_IMPROVED", Data: data}
	case syntaxhealth.TransitionParseIncomplete:
		return &toolrejection.ToolReject{Code: "MUTATION_PARSE_INCOMPLETE", Data: data}
	default:
		return &toolrejection.ToolReject{Code: "MUTATION_PARSE_FAILED", Data: data}
	}
}

func syntaxRejectData(tool, path string, change syntaxhealth.Change) map[string]any {
	data := change.FeedbackFacts("candidate")
	data["tool"], data["path"] = tool, path

	return data
}
