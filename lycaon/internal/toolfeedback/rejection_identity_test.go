package toolfeedback

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestObservedFailureIdentitySurvivesSharedTokensAndNewTools(t *testing.T) {
	bp := stockBlockPlane(t)
	formatter := bp.Renderer.Reject.(*guidance.StaticRejectFormatter)
	for _, tool := range []string{"git_commit", "git_restore", "read", "write", "future_tool"} {
		for _, code := range []string{
			"GIT_SIGNING_UNSUPPORTED", "GIT_REPO_CONFIG_UNSAFE",
			"GIT_COMMIT_PATH_DENIED", "GIT_RESTORE_PATH_DENIED", "READ_PATH_NOT_FOUND",
		} {
			t.Run(tool+"/"+code, func(t *testing.T) {
				reject := &toolrejection.ToolReject{Code: policycodetest.Resolve(t, code), Data: map[string]any{"path": "AGENTS.md", "reason": "fixture failure"}}
				err := bp.RejectObservation(t.Context(), tool, "coordinator", nil, reject)
				if err == nil {
					err = toolrejection.RenderReject(reject, formatter)
				}
				refusal, ok := guidance.RefusalFromError(err)
				if !ok || refusal.Code().String() != code {
					t.Fatalf("failure %s became %v", code, err)
				}
				if !errors.Is(err, reject) {
					t.Fatalf("original typed failure was lost: %v", err)
				}
				if got := toolrejection.AsToolReject(err); got == nil || got.Code != reject.Code {
					t.Fatalf("original typed failure facts lost: %v", err)
				}
			})
		}
	}
}

type failingRejectFormatter struct{}

func (failingRejectFormatter) Format(string, map[string]any) (string, error) {
	return "", errors.New("fixture template failure")
}

func TestRejectedOperationSurvivesFormatterFailure(t *testing.T) {
	bp := stockBlockPlane(t)
	bp.Renderer.Reject = failingRejectFormatter{}
	reject := &toolrejection.ToolReject{Code: policycode.GitSigningUnsupported, Data: map[string]any{"reason": "signature unavailable"}}
	err := bp.RejectObservation(t.Context(), "git_commit", "coordinator", nil, reject)
	refusal, ok := guidance.RefusalFromError(err)
	if !ok || refusal.Code().String() != reject.Code.String() || !errors.Is(err, reject) {
		t.Fatalf("formatter failure replaced original rejection: %v", err)
	}
}
