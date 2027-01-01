package workerharness

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// Verify runs an ordinary confined check and records its evidence
// while the deterministic runner owns the worker's claim.
func (m *Service) Verify(ctx context.Context, child *api.Session, job *api.WorkerTask, command string) (_ *tools.SourceRunCapture, retErr error) {
	if !configdir.IsHarnessChannel() {
		return nil, fmt.Errorf("worker preparation requires an isolated harness")
	}
	ctx = workercontext.WithJob(ctx, job.ID)
	profile, err := m.Profiles.PromptToolProfile(ctx, child)
	if err != nil {
		return nil, err
	}
	tctx, err := m.Context.Build(ctx, child, profile, inject.Machine{})
	if err != nil {
		return nil, err
	}
	tctx.Identity.WorkerJobID = job.ID
	tctx, err = m.Workspaces.Enrich(ctx, child, tctx)
	if err != nil {
		return nil, err
	}
	tctx.Identity.ToolCallID = uuid.NewString()
	tctx.Identity.MessageID = uuid.NewString()
	tctx.Effects.Out = &tools.ToolInvocationOut{}
	source := commandprogram.CheckCommand
	if !commandsurface.SameCommandLine(command, m.Verification.SourceVerifyCommand(ctx, job.WorkspaceRoot)) {
		source = "{ " + command + "\n} | " + commandprogram.CheckCommand
	}
	args := map[string]any{"command": source}
	if m.invocations != nil {
		contract, _ := toolcontract.Lookup(toolcontract.ToolCommand)
		argsDigest, digestErr := invocation.ArgsDigest(args)
		if digestErr != nil {
			return nil, digestErr
		}
		receipt, beginErr := m.invocations.Begin(ctx, invocation.Start{
			ProjectID:  child.ProjectID,
			SessionID:  child.ID,
			ToolCallID: tctx.Identity.ToolCallID,
			ToolName:   toolcontract.ToolCommand,
			Args:       args,
			Contract:   contract,
		})
		if beginErr != nil {
			return nil, beginErr
		}
		tctx.Invocation = tools.RecordedInvocation(
			receipt, m.invocations,
			child.ProjectID, child.ID, tctx.Identity.MessageID, tctx.Identity.ToolCallID,
			toolcontract.ToolCommand, argsDigest, contract,
		)
		defer func() {
			ownerInvoked := tctx.Effects.Out != nil && tctx.Effects.Out.OwnerInvoked
			status := api.InvocationStatusCompleted
			evidenceKind := "source_run"
			invoked := ownerInvoked
			invokedUnknown := false
			var evidenceRef string
			var failure *api.InvocationFailure
			var rev, rootDigest, verdict string
			if tctx.Effects.Out != nil && tctx.Effects.Out.SourceRun != nil {
				rev = tctx.Effects.Out.SourceRun.SourceRevision
				rootDigest = tctx.Effects.Out.SourceRun.SourceRootDigest
				verdict = tctx.Effects.Out.SourceRun.Verdict
				evidenceRef = tctx.Effects.Out.SourceRun.CheckID
			}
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
					failure = &api.InvocationFailure{Code: "HARNESS_VERIFY_FAILED", Class: "execution_error"}
				}
			}
			if _, settleErr := m.invocations.Settle(context.WithoutCancel(ctx), receipt.ID, invocation.Settlement{
				Status:           status,
				Invoked:          invoked,
				InvokedUnknown:   invokedUnknown,
				EvidenceKind:     evidenceKind,
				EvidenceRef:      evidenceRef,
				Failure:          failure,
				SourceRevision:   rev,
				SourceRootDigest: rootDigest,
				SourceVerdict:    verdict,
			}); settleErr != nil && retErr == nil {
				retErr = fmt.Errorf("settle child verification receipt: %w", settleErr)
			}
		}()
	}
	_, err = m.tools.Run(ctx, toolcontract.ToolCommand, args, tctx)
	if err != nil {
		return nil, err
	}
	run := tctx.Effects.Out.SourceRun
	if run == nil || run.CheckID == "" || !run.IsCheck || run.SourceRevision == "" || run.SourceRootDigest == "" || run.Verdict == "" {
		return nil, fmt.Errorf("worker verification did not produce a source-bound terminal receipt")
	}
	m.Verification.RecordSourceRunEvidence(ctx, child.ID, child, toolcontract.ToolCommand, *run)
	if err := m.verifyPreparedWorkerEvidence(ctx, child, job, run); err != nil {
		return nil, err
	}
	return run, nil
}

func (m *Service) verifyPreparedWorkerEvidence(ctx context.Context, child *api.Session, job *api.WorkerTask, run *tools.SourceRunCapture) error {
	receipts, err := m.Verification.WorkerSourceRuns(ctx, child.ID)
	if err != nil {
		return err
	}
	proof, err := m.proof(ctx, job, receipts, m.Verification.SourceVerifyCommand(ctx, job.WorkspaceRoot), m.Verification.WorkerRevision(ctx, job))
	if err != nil {
		return fmt.Errorf("inspect prepared worker changes: %w", err)
	}
	// A different passing check cannot certify this invocation, even on a clean overlay.
	var retained bool
	for _, receipt := range proof.InvocationReceipts {
		if receipt.CheckID != run.CheckID {
			continue
		}
		if receipt.Tool != toolcontract.ToolCommand || !receipt.IsCheck || receipt.Status != api.InvocationStatusCompleted ||
			receipt.Verdict != run.Verdict || receipt.SourceRevision != run.SourceRevision ||
			receipt.SourceRootDigest != run.SourceRootDigest || receipt.SourceRevision != proof.SourceRevision ||
			receipt.SourceRootDigest != proof.SourceRootDigest {
			return fmt.Errorf("worker verification receipt does not match the current source and result")
		}
		retained = true
	}
	if !retained {
		return fmt.Errorf("worker validation was not retained by the evidence store")
	}
	status, reason, _ := workercompletion.SourceEvidenceView(proof)
	expected := workercompletion.EvidenceStatusSatisfied
	if proof.Changed != nil && !proof.Changed.Empty() && run.Verdict != api.SourceVerdictPassed {
		expected = workercompletion.EvidenceStatusUnmet
	}
	if status != expected {
		return fmt.Errorf("prepared overlay validation is %s: %s", status, reason)
	}
	return nil
}
