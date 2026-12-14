package toolexecution

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestCredentialFileAdmissionSanitizesRejectionAndPreservesRetryableCoverageIssue(t *testing.T) {
	t.Run("raw-os-error-is-sanitized", func(t *testing.T) {
		registry := tools.NewDefaultRegistry()
		registerTestDefinition(t, registry, "probe", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
			return "unexpected", nil
		})
		executor := NewExecutor(nil, registry, "implement")
		tc := fixtureToolContext(t.TempDir())
		tc.Identity.ProjectID = "project"
		tc.Effects.CredentialFiles = &unavailableCredentialIndex{
			failure: errors.New("open /Users/secret/project/.env: permission denied"),
		}
		_, err := executor.Invoke(t.Context(), "probe", map[string]any{}, tc)
		reject := toolrejection.AsToolReject(err)
		if reject == nil || reject.Code != toolrejection.OutboundSecretScreenFailedCode || reject.Retryable {
			t.Fatalf("reject = %+v (err=%v)", reject, err)
		}
		reason, _ := reject.Data["reason"].(string)
		if strings.Contains(reason, "/Users/secret") || strings.Contains(reason, ".env") {
			t.Fatalf("tool rejection leaked raw path: %q", reason)
		}
	})

	t.Run("recoverable-coverage-issue-sets-retryable-and-reason", func(t *testing.T) {
		registry := tools.NewDefaultRegistry()
		registerTestDefinition(t, registry, "probe", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
			return "unexpected", nil
		})
		executor := NewExecutor(nil, registry, "implement")
		tc := fixtureToolContext(t.TempDir())
		tc.Identity.ProjectID = "project"
		tc.Effects.CredentialFiles = &unavailableCredentialIndex{
			failure: &projectroot.CoverageIssue{
				Message:   "File watcher coverage was lost while screening project root \"main\".",
				Reason:    projectroot.CoverageReasonCoverageLost,
				Retryable: true,
				Cause:     projectroot.ErrCoverageLost,
			},
		}
		_, err := executor.Invoke(t.Context(), "probe", map[string]any{}, tc)
		reject := toolrejection.AsToolReject(err)
		if reject == nil || reject.Code != toolrejection.OutboundSecretScreenFailedCode || !reject.Retryable {
			t.Fatalf("reject = %+v (err=%v), want retryable CoverageIssue reject", reject, err)
		}
		if reject.Data["fault_stage"] != secretmatch.FaultStageManagedSecretStore || reject.Data["coverage_reason"] != projectroot.CoverageReasonCoverageLost {
			t.Fatalf("reject data = %+v", reject.Data)
		}
	})
}
