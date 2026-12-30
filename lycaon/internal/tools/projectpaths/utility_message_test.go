package projectpaths

import (
	"fmt"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/osrefusal"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestUtilityFailureKeepsSystemFactsAcrossStageOutcomes(t *testing.T) {
	for _, tc := range []struct {
		errno syscall.Errno
		kind  osrefusal.Kind
	}{
		{syscall.EPERM, osrefusal.KindSystemRefused},
		{syscall.EACCES, osrefusal.KindFilePermissions},
		{syscall.EROFS, osrefusal.KindSystemProtection},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			stage := &tools.ToolInvocationOut{}
			msg, ok := UtilityFailure(stage, "folder/file", fmt.Errorf("open: %w", tc.errno))
			if !ok || msg != UtilityMessage(tc.errno) {
				t.Fatalf("utility diagnostic = %q, reported = %v", msg, ok)
			}
			UtilityFailure(stage, "another", syscall.EACCES)
			for _, scope := range []tools.MergeScope{tools.MergeStageOK, tools.MergeStageFailed} {
				program, call := &tools.ToolInvocationOut{}, &tools.ToolInvocationOut{}
				program.MergeChild(t.Context(), stage, scope)
				call.MergeChild(t.Context(), program, tools.MergeProgram)
				ref := call.Facts.SystemRefusal
				if ref == nil || ref.Kind != tc.kind || ref.Path != "folder/file" || ref.Errno != tc.errno {
					t.Fatalf("stage %v lost first refusal: %+v", scope, ref)
				}
			}
		})
	}
	out := &tools.ToolInvocationOut{}
	if _, ok := UtilityFailure(out, "blocked", &toolrejection.ToolReject{Code: policycode.SurveyPathEscape}); ok || out.Facts.SystemRefusal != nil {
		t.Fatal("a sandbox refusal became an ordinary operating system error")
	}
}
