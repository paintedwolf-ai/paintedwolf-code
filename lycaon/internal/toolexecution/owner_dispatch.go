package toolexecution

import (
	"context"
	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/writescope"
)

func turnReachKnown(tc tools.ToolContext) bool {
	return len(tc.Turn.TurnOfferedToolNames) > 0 || tc.Turn.TurnToolPlan.Compiled() || tc.Turn.TurnPrograms != nil
}

func invocationContext(ctx context.Context, tc tools.ToolContext) context.Context {
	ctx = people.WithoutCaller(ctx)
	ctx = gitexec.AgentEntry(ctx)
	if !toolreach.FromContext(ctx).Known() && turnReachKnown(tc) {
		ctx = toolreach.WithRequest(ctx, tools.TurnReach(tc))
	}
	if tc.Invocation.ToolName != "" && tc.Invocation.Contract.Owner != "" {
		ctx = tools.WithRecoveryContract(ctx, tc.Invocation.ToolName, tc.Invocation.Contract)
	}
	ctx = tools.SandboxScopeContext(ctx, tc)
	ctx = authzledger.WithInvocation(ctx, tc.Identity.SessionID, tc.Identity.ParentSessionID, tc.Identity.ToolCallID)
	sessionFacts := curationctx.SessionFrom(ctx)
	mode := sessionFacts.Mode
	if tc.Source.AskMode && mode == "" {
		mode = "ask"
	}
	surfaceID := tc.Turn.TurnSurfaceID
	if surfaceID == "" {
		surfaceID = sessionFacts.Surface
	}
	ctx = curationctx.WithSession(ctx, curationctx.Session{
		SessionID:       tc.Identity.SessionID,
		OwnerPersonID:   sessionFacts.OwnerPersonID,
		Posture:         sessionFacts.Posture,
		Mode:            mode,
		Surface:         surfaceID,
		ProjectID:       tc.Identity.ProjectID,
		Agent:           tc.Identity.Agent,
		ParentSessionID: tc.Identity.ParentSessionID,
		ToolCallID:      tc.Identity.ToolCallID,
		ProjectDir:      tc.ActiveRootPath(),
	})
	return ctx
}

// prepareOwnerDispatch shares the complete final screening/review phase between
// structured and typed native interfaces. Owners receive the resolved arguments
// that passed the existing boundary, rather than the adapter's earlier input.
func (e *Executor) prepareOwnerDispatch(ctx context.Context, qualifiedName, profileID string, canonicalArgs map[string]any, tc *tools.ToolContext, observation *programPolicyObservation) (context.Context, map[string]any, error) {
	// Handlers execute against resolved arguments and echo against these.
	tc.Effects.CanonicalArgs = canonicalArgs
	ctx = secretcap.WithResolution(ctx, tc.Effects.Secrets)
	executionArgs := tc.Effects.Secrets.Arguments
	if err := e.Secrets.screenArgvSecrets(ctx, qualifiedName, executionArgs, *tc); err != nil {
		return ctx, nil, err
	}
	if err := e.Secrets.screenFileSecrets(ctx, qualifiedName, executionArgs, *tc); err != nil {
		return ctx, nil, err
	}
	// The screened save is a file tool's transport.
	if tc.Invocation.Contract.SecretReferenceSurface.IsFile() {
		if err := tc.Effects.Secrets.Precheck(ctx, nil); err != nil {
			return ctx, nil, e.Rejections.rejectBeforeInvoke(ctx, qualifiedName, profileID, canonicalArgs, toolrejection.HeldHandOffReject(string(secretmatch.SurfaceFile), err))
		}
	}
	tc.Execution.ProcessReview = e.Process.processReviewer(qualifiedName, canonicalArgs, *tc)
	tc.Files.FileChangeReview = e.Boundary.fileChangeReviewer(qualifiedName, canonicalArgs, *tc)
	tc.Files.WriteScope = e.Boundary.writeScopeCheck(qualifiedName)
	if e.Rejections.blockPlane != nil {
		for _, anchor := range []string{oar.AnchorToolPreInvoke, oar.AnchorToolHandler} {
			var err error
			if observation != nil {
				err = observation.evaluate(ctx, e.Rejections.blockPlane, anchor, profileID)
			} else {
				err = e.Rejections.blockPlane.Evaluate(ctx, anchor, qualifiedName, profileID, canonicalArgs, nil)
			}
			if err != nil {
				return ctx, nil, err
			}
		}
	}
	return ctx, executionArgs, nil
}

// writeScopeCheck judges every place a prepared change reaches, so an operation
// falls under the write scope without asking for it. Owners check the named
// path earlier only to refuse before they prepare anything.
func (e *Boundary) writeScopeCheck(tool string) tools.WriteScopeCheck {
	source, ok := e.Metadata.policy.(interface{ WriteBoundary() *sandbox.Boundary })
	if !ok {
		return nil
	}
	boundary := source.WriteBoundary()
	if boundary == nil {
		return nil
	}
	return writescope.Check(boundary, tool)
}
