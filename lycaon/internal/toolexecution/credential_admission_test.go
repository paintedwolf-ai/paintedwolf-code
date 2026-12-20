package toolexecution

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/await/awaittest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

type unavailableCredentialIndex struct {
	project string
	failure error
}

func (*unavailableCredentialIndex) Start(string) {}
func (i *unavailableCredentialIndex) Current(_ context.Context, projectID string) (bool, error) {
	i.project = projectID
	return i.failure == nil, i.failure
}
func (i *unavailableCredentialIndex) Await(_ context.Context, wait tools.CredentialWait) error {
	i.project = wait.ProjectID
	return i.failure
}
func (*unavailableCredentialIndex) ForgetProject(context.Context, string) error { return nil }
func (*unavailableCredentialIndex) RetryCoverage(string)                        {}
func (*unavailableCredentialIndex) Delivered(context.Context, tools.CredentialFileRead) error {
	return nil
}
func (*unavailableCredentialIndex) Authored(context.Context, tools.AuthoredCredentialValues) error {
	return nil
}

func TestCredentialFileAdmissionPrecedesToolDispatch(t *testing.T) {
	for _, mode := range []struct {
		name    string
		program bool
	}{{"tool", false}, {"program", true}} {
		for _, failure := range []error{errors.New("capture unavailable"), context.Canceled} {
			t.Run(mode.name+"/"+failure.Error(), func(t *testing.T) {
				registry := tools.NewDefaultRegistry()
				dispatched := false
				registerTestDefinition(t, registry, "probe", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
					dispatched = true
					return "unexpected", nil
				})
				executor := NewExecutor(nil, registry, "implement")
				if mode.program {
					executor.programEntries = map[string]func(map[string]any) bool{"probe": nil}
				}
				index := &unavailableCredentialIndex{failure: failure}
				tc := fixtureToolContext(t.TempDir())
				tc.Identity.ProjectID = "project"
				tc.Effects.CredentialFiles = index
				output, err := executor.Invoke(t.Context(), "probe", map[string]any{}, tc)
				reject := toolrejection.AsToolReject(err)
				if output != "" || dispatched || index.project != "project" || reject == nil || reject.Code != policycode.OutboundSecretScreenFailed || reject.Data["fault_stage"] != secretmatch.FaultStageManagedSecretStore {
					t.Fatalf("output=%q dispatched=%v project=%q reject=%+v error=%v", output, dispatched, index.project, reject, err)
				}
			})
		}
	}
}

func TestCredentialFileAdmissionReturnsCallerCancellation(t *testing.T) {
	for _, program := range []bool{false, true} {
		registry := tools.NewDefaultRegistry()
		registerTestDefinition(t, registry, "probe", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			return "unexpected", nil
		})
		executor := NewExecutor(nil, registry, "implement")
		if program {
			executor.programEntries = map[string]func(map[string]any) bool{"probe": nil}
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		tc := fixtureToolContext(t.TempDir())
		tc.Identity.ProjectID = "project"
		tc.Effects.CredentialFiles = &unavailableCredentialIndex{failure: context.Canceled}
		output, err := executor.Invoke(ctx, "probe", map[string]any{}, tc)
		if output != "" || !errors.Is(err, context.Canceled) || toolrejection.AsToolReject(err) != nil {
			t.Fatalf("program=%v output=%q error=%v", program, output, err)
		}
	}
}

func TestCredentialFileAdmissionAllowsReadyIndexForBothEntries(t *testing.T) {
	for _, program := range []bool{false, true} {
		registry := tools.NewDefaultRegistry()
		dispatched := false
		registerTestDefinition(t, registry, "probe", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			dispatched = true
			return "dispatched", nil
		})
		executor := NewExecutor(nil, registry, "implement")
		if program {
			executor.programEntries = map[string]func(map[string]any) bool{"probe": nil}
		}
		index := &unavailableCredentialIndex{}
		tc := fixtureToolContext(t.TempDir())
		tc.Identity.ProjectID = "project"
		tc.Effects.CredentialFiles = index
		output, err := executor.Invoke(t.Context(), "probe", map[string]any{}, tc)
		if err != nil || output != "dispatched" || !dispatched || index.project != "project" {
			t.Fatalf("program=%v output=%q dispatched=%v project=%q error=%v", program, output, dispatched, index.project, err)
		}
	}
}

func TestCredentialAdmissionEmitsValueFreeEnterAndExitPhases(t *testing.T) {
	var mu sync.Mutex
	var phases []awaitstore.PhaseRecord
	phaseCtx := awaittest.CapturePhases(t, func(rec awaitstore.PhaseRecord) {
		mu.Lock()
		phases = append(phases, rec)
		mu.Unlock()
	})

	registry := tools.NewDefaultRegistry()
	registerTestDefinition(t, registry, "probe", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "ok", nil
	})
	executor := NewExecutor(nil, registry, "implement")
	tc := fixtureToolContext(t.TempDir())
	tc.Identity.SessionID = "s-admit"
	tc.Identity.ToolCallID = "call-admit"
	tc.Identity.ProjectID = "project"
	if _, err := executor.Invoke(phaseCtx, "probe", map[string]any{}, tc); err != nil {
		t.Fatalf("invoke without credential index: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(phases) != 2 || phases[0].Phase != "tool_admission_enter" || phases[1].Phase != "tool_admission_exit" {
		t.Fatalf("admission phases = %+v", phases)
	}
}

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
