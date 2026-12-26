package toolexecution

import (
	"slices"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/tools"

	"github.com/lycaon/lycaon/internal/fspath"
)

func invocationFiles(tool string, args map[string]any, tc tools.ToolContext) []string {
	if tool == "command" && tc.Execution.Capture != nil {
		return slices.Clone(tc.Execution.Capture.Files)
	}
	return filesFromArgs(tool, args, tc.Invocation.PathArguments, tc.Invocation.NativeOperation)
}

func policyFiles(eval platform.PolicyContext) []string {
	if eval.ToolName == "command" && tools.CaptureInvocation(eval.ToolArgs) {
		return slices.Clone(eval.ResolvedFiles)
	}
	return filesFromArgs(eval.ToolName, eval.ToolArgs, eval.PathArguments, eval.NativeOperation)
}

// Unresolved entries remain empty so partial resolution cannot widen a grant.
func ResolvedApprovalFiles(tool string, args map[string]any, tc tools.ToolContext) []string {
	files := invocationFiles(tool, args, tc)
	if len(files) == 0 {
		return nil
	}
	resolved := make([]string, len(files))
	for i, path := range files {
		abs, err := tools.ApprovalFilePath(tc, path)
		if err == nil {
			resolved[i] = fspath.CanonicalPath(abs)
		}
	}
	return resolved
}
