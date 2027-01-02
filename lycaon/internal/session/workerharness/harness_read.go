package workerharness

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// Read performs one ordinary read inside a scripted worker child so
// the observation lands in the child's transcript and evidence ledger exactly as
// a model-driven read would. It returns the minted evidence handle and content.
func (m *Service) Read(ctx context.Context, child *api.Session, job *api.WorkerTask, path string) (_ string, _ string, retErr error) {
	if !configdir.IsHarnessChannel() {
		return "", "", fmt.Errorf("worker preparation requires an isolated harness")
	}
	profile, err := m.Profiles.PromptToolProfile(ctx, child)
	if err != nil {
		return "", "", err
	}
	tctx, err := m.Context.Build(ctx, child, profile, inject.Machine{})
	if err != nil {
		return "", "", err
	}
	tctx.Identity.WorkerJobID = job.ID
	tctx, err = m.Workspaces.Enrich(ctx, child, tctx)
	if err != nil {
		return "", "", err
	}
	tctx.Identity.ToolCallID = uuid.NewString()
	tctx.Identity.MessageID = uuid.NewString()
	tctx.Effects.Out = &tools.ToolInvocationOut{}
	commandArgs := map[string]any{"command": fmt.Sprintf("cat %q", path)}
	if m.invocations != nil {
		contract, _ := toolcontract.Lookup("command")
		argsDigest, digestErr := invocation.ArgsDigest(commandArgs)
		if digestErr != nil {
			return "", "", digestErr
		}
		receipt, beginErr := m.invocations.Begin(ctx, invocation.Start{
			ProjectID:  child.ProjectID,
			SessionID:  child.ID,
			ToolCallID: tctx.Identity.ToolCallID,
			ToolName:   "command",
			Args:       commandArgs,
			Contract:   contract,
		})
		if beginErr != nil {
			return "", "", beginErr
		}
		tctx.Invocation = tools.RecordedInvocation(
			receipt, m.invocations,
			child.ProjectID, child.ID, tctx.Identity.MessageID, tctx.Identity.ToolCallID,
			"command", argsDigest, contract,
		)
		defer func() {
			ownerInvoked := tctx.Effects.Out != nil && tctx.Effects.Out.OwnerInvoked
			status := api.InvocationStatusCompleted
			evidenceKind := "observation"
			invoked := ownerInvoked
			invokedUnknown := false
			var failure *api.InvocationFailure
			if retErr != nil {
				if toolrejection.CallInterrupted(ctx, retErr) {
					status = api.InvocationStatusInterrupted
					evidenceKind = "interrupted"
					ran := invocation.InterruptedRun(ctx, m.invocations, receipt, ownerInvoked)
					invoked, invokedUnknown = ran != nil && *ran, ran == nil
					failure = &api.InvocationFailure{
						Code:      policycode.ToolOwnerInterrupted.String(),
						Class:     "interrupted",
						Retryable: ran != nil && !*ran,
					}
				} else {
					status = api.InvocationStatusError
					evidenceKind = "error"
					failure = &api.InvocationFailure{Code: "HARNESS_READ_FAILED", Class: "execution_error"}
				}
			}
			if _, settleErr := m.invocations.Settle(context.WithoutCancel(ctx), receipt.ID, invocation.Settlement{
				Status:         status,
				Invoked:        invoked,
				InvokedUnknown: invokedUnknown,
				EvidenceKind:   evidenceKind,
				Failure:        failure,
			}); settleErr != nil && retErr == nil {
				retErr = fmt.Errorf("settle child read receipt: %w", settleErr)
			}
		}()
	}
	content, err := m.tools.Run(ctx, "command", commandArgs, tctx)
	if err != nil {
		return "", "", err
	}
	projectDir, err := m.Workspace.ActivePath(ctx, child)
	if err != nil {
		return "", "", err
	}
	args := map[string]any{"path": m.transcript.ScreenSessionText(ctx, child.ID, path)}
	output := evidence.ToolOutput{Body: m.transcript.ScreenSessionText(ctx, child.ID, content)}
	handle, patched, err := m.evidenceStore.CommitEvidenceToolOutput(ctx, child.ID, projectDir, "read", args, output, "", nil)
	if err != nil {
		return "", "", err
	}
	assistant := api.Message{
		ID: tctx.Identity.MessageID, Role: api.MessageRoleAssistant, Origin: api.MessageOriginHost,
		Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
		ToolCalls: []api.ToolCall{{Name: "read", ID: tctx.Identity.ToolCallID, Args: args}},
	}
	result := api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleTool, Origin: api.MessageOriginTool,
		Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted, Content: patched,
		EvidenceHandles: []string{handle},
		ToolResult:      &api.ToolResult{Content: patched, Tool: "read", ToolCallID: tctx.Identity.ToolCallID, AssistantMessageID: assistant.ID, ToolArgs: args, Outcome: api.ToolResultOutcomeCompleted},
	}
	if err := m.transcript.Append(ctx, child.ID, assistant, result); err != nil {
		return "", "", err
	}
	return handle, patched, nil
}
