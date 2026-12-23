package workerharness

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// Read runs one ordinary read inside a scripted worker child and records the
// command it ran in the child's transcript and evidence ledger, as a
// model-driven read is. It returns the command's evidence handle and content.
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
	args := map[string]any{"command": fmt.Sprintf("cat %q", path)}
	if m.invocations != nil {
		contract, _ := toolcontract.Lookup("command")
		argsDigest, digestErr := invocation.ArgsDigest(args)
		if digestErr != nil {
			return "", "", digestErr
		}
		receipt, beginErr := m.invocations.Begin(ctx, invocation.Start{
			ProjectID:  child.ProjectID,
			SessionID:  child.ID,
			ToolCallID: tctx.Identity.ToolCallID,
			ToolName:   "command",
			Args:       args,
			Contract:   contract,
		})
		if beginErr != nil {
			return "", "", beginErr
		}
		tctx.Invocation = tools.Invocation{
			ID:             receipt.ID,
			ProjectID:      child.ProjectID,
			SessionID:      child.ID,
			MessageID:      tctx.Identity.MessageID,
			ToolCallID:     tctx.Identity.ToolCallID,
			ToolName:       "command",
			ArgsDigest:     argsDigest,
			ContractDigest: contract.Digest(),
			Contract:       contract,
		}
		defer func() {
			status := api.InvocationStatusCompleted
			evidenceKind := "observation"
			var failure *api.InvocationFailure
			if retErr != nil {
				if ctx.Err() != nil {
					status = api.InvocationStatusInterrupted
					evidenceKind = "interrupted"
					failure = &api.InvocationFailure{Code: policycode.ToolOwnerInterrupted.String(), Class: "interrupted"}
				} else {
					status = api.InvocationStatusError
					evidenceKind = "error"
					failure = &api.InvocationFailure{Code: "HARNESS_READ_FAILED", Class: "execution_error"}
				}
			}
			if _, settleErr := m.invocations.Settle(context.WithoutCancel(ctx), receipt.ID, invocation.Settlement{
				Status:       status,
				Invoked:      true,
				EvidenceKind: evidenceKind,
				Failure:      failure,
			}); settleErr != nil && retErr == nil {
				retErr = fmt.Errorf("settle child read receipt: %w", settleErr)
			}
		}()
	}
	content, err := m.tools.Run(ctx, "command", args, tctx)
	if err != nil {
		return "", "", err
	}
	program := tctx.Effects.Out.CommandProgram
	if program == nil {
		return "", "", fmt.Errorf("worker read did not produce a command receipt")
	}
	handle, err := m.evidenceStore.CommitProgramObservation(ctx, child.ID, "command", program, content)
	if err != nil {
		return "", "", err
	}
	handles := []string{handle}
	for _, delivery := range tctx.Effects.Out.SourceDeliveries {
		handles = append(handles, delivery.Handle)
	}
	for _, tagged := range slices.Backward(handles) {
		content = guidance.PrependHandleTag(content, tagged)
	}
	assistant := api.Message{
		ID: tctx.Identity.MessageID, Role: api.MessageRoleAssistant, Origin: api.MessageOriginHost,
		Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
		ToolCalls: []api.ToolCall{{Name: "command", ID: tctx.Identity.ToolCallID, Args: args}},
	}
	result := api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleTool, Origin: api.MessageOriginTool,
		Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted, Content: content,
		EvidenceHandles: handles,
		ToolResult: &api.ToolResult{Content: content, Tool: "command", ToolCallID: tctx.Identity.ToolCallID, AssistantMessageID: assistant.ID,
			ToolArgs: args, CommandProgram: program, Outcome: api.ToolResultOutcomeCompleted},
	}
	if err := m.transcriptStore.AppendMessages(ctx, child.ID, assistant, result); err != nil {
		return "", "", err
	}
	return handle, content, nil
}
