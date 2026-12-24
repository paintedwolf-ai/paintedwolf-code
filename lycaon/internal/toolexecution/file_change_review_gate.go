package toolexecution

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// callAction is the action of the running call without its files, which each
// question about it adds.
func callAction(tool string, args map[string]any, tc tools.ToolContext, confReq confine.Request) hitl.ProposedAction {
	return hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			NativeInputs: tc.Invocation.NativeInputs,
			// Command and entry-tool rules judge the stage that made these changes.
			BoundStages:        toolcontract.CloneExecutionStages(tc.Invocation.NativeStages),
			Tool:               tool,
			EntryTool:          tc.Invocation.EntryTool,
			Args:               args,
			ApprovedFileAccess: append([]pathgrant.Path(nil), tc.Files.ApprovedFileAccess...),
			ActionID:           tc.EffectActionID(),
		},
		Scope: hitl.ActionScope{
			ProjectID:          tc.Identity.ProjectID,
			ProjectDir:         tc.ActiveRootPath(),
			Folders:            tools.ProjectFolders(tc),
			SessionID:          tc.Identity.SessionID,
			RootSessionID:      tc.ChatSessionID(),
			SessionScratchRoot: tc.Host.SessionScratchDir,
			SessionOutputRoot:  tc.Host.SessionOutputDir,
			GrantedWriteRoots:  append([]string(nil), confReq.GrantedWriteRoots...),
		},
		Execution: hitl.ActionExecution{Contained: hitl.ContainedForRequest(confReq)},
	}
}

// reviewedAs lets the receipt of the call's own approval answer for action, a
// part of that call.
func reviewedAs(action *hitl.ProposedAction, args map[string]any, tc tools.ToolContext, confReq confine.Request) {
	if review := tc.CurrentActionReview(args, confReq); review != nil {
		review.ActionKey = hitl.ActionKeyForCurrentReview(*action)
		action.Invocation.CurrentActionReview = review
	}
}

// leftOutFiles returns what the call's searches and listings pass over. A call
// that changes files is asked about everything in the folders it names instead.
func (e *Boundary) leftOutFiles(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext) sandbox.LeftOutFiles {
	if e.Approvals.approvalGate == nil {
		return nil
	}
	confReq := e.actionConfineRequest(ctx, tc)
	action := callAction(tool, args, tc, confReq)
	reviewedAs(&action, args, tc, confReq)
	// Stored listings outlive the call that asked for them.
	holds := e.Approvals.approvalGate.ReadHolds(context.WithoutCancel(ctx), action)
	targets := nativePathTargetsFromArgs(tool, args, tc.Invocation.NativeOperation)
	if holds != nil && slices.ContainsFunc(targets, func(target hitl.NativePathTarget) bool { return target.Write }) {
		asked := *holds
		asked.Of = func(path string, places []projectroot.Place) (hitl.ApprovalRuleMatch, bool) {
			if slices.ContainsFunc(targets, func(target hitl.NativePathTarget) bool {
				named, err := tools.ApprovalFilePath(tc, target.Path)
				return err == nil && confine.PathAtOrUnder(path, fspath.CanonicalPath(named))
			}) {
				return hitl.ApprovalRuleMatch{}, false
			}
			return holds.Of(path, places)
		}
		holds = &asked
	}
	return tools.NewLeftOutFiles(tc, holds)
}

func (e *Boundary) fileChangeReviewer(tool string, args map[string]any, tc tools.ToolContext) tools.FileChangeReviewer {
	var classifyOnce sync.Once
	var classifyPolicy func(string) (hitl.AgentPolicyTarget, bool)
	policyTarget := func(path string) (hitl.AgentPolicyTarget, bool) {
		classifyOnce.Do(func() {
			classifyPolicy = hitl.AgentPolicyTargetClassifier(tools.HostWriteRoot(tc), tools.ConfineRootsForAction(tc)...)
		})
		return classifyPolicy(path)
	}
	return func(ctx context.Context, changes []tools.FileChange) error {
		if e.Approvals.approvalGate == nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			for _, change := range changes {
				if change.RecoveryLoss {
					return &toolrejection.ToolReject{Code: policycode.SourceRecoveryApprovalUnavailable, Data: map[string]any{"path": change.Path}}
				}
				if change.Preview.Target == tools.FileChangeTargetIndex {
					continue
				}
				for _, path := range []string{change.Path, change.FromPath} {
					if path == "" {
						continue
					}
					if _, policy := policyTarget(path); policy {
						return &toolrejection.ToolReject{Code: policycode.FileChangeApprovalUnavailable, Data: map[string]any{"path": path}}
					}
				}
			}
			return nil
		}
		confReq := e.actionConfineRequest(ctx, tc)
		action := callAction(tool, args, tc, confReq)
		files, policies := map[string]bool{}, map[string]bool{}
		placer := tools.NewFilePlacer(tc)
		for _, change := range changes {
			action.Mutations.RecoveryLoss = action.Mutations.RecoveryLoss || change.RecoveryLoss
			for _, path := range []string{change.Path, change.FromPath} {
				if path != "" && !files[path] {
					files[path] = true
					action.Invocation.Files = append(action.Invocation.Files, path)
					action.Invocation.NativePathTargets = append(action.Invocation.NativePathTargets, hitl.NativePathTarget{Path: path, Write: true})
					action.Invocation.ResolvedFiles = append(action.Invocation.ResolvedFiles, fspath.CanonicalPath(path))
					action.Invocation.Places = append(action.Invocation.Places, placer.OfChange(ctx, change, path))
				}
				if change.Preview.Target == tools.FileChangeTargetIndex || policies[path] {
					continue
				}
				if target, policy := policyTarget(path); policy {
					policies[path] = true
					action.Mutations.AgentPolicy = append(action.Mutations.AgentPolicy, target)
				}
			}
			action.Mutations.FileChanges = append(action.Mutations.FileChanges, change.Preview)
		}
		// The tool call's receipt already matches this invocation, its arguments
		// and its boundary. The changes are part of that action, so its approval
		// holds for them as far as it named their files and reasons.
		reviewedAs(&action, args, tc, confReq)
		result, err := e.Approvals.approvalGate.Evaluate(ctx, action)
		if err != nil {
			return err
		}
		if result != nil && result.Denied {
			return &toolrejection.ToolReject{Code: result.DenyCode, Data: map[string]any{"path": result.DenySubject, "tool": tool}}
		}
		if !result.Required() {
			return nil
		}
		if tc.ConsumeContentApproval(changes) {
			return nil
		}
		if e.Approvals.checkpointMgr == nil {
			return fmt.Errorf("file change approval checkpoints not configured")
		}
		_, err = e.Approvals.awaitActionApproval(ctx, action, args, tc, result)
		return err
	}
}

// readsNeedAnswer reports whether what a file change reads needs an answer of
// its own. The review of the changes sees only the files that change, so a
// person is asked before the run.
func (e *Approvals) readsNeedAnswer(ctx context.Context, eval platform.PolicyContext, decision *platform.PolicyDecision) (bool, error) {
	if !decision.RequiresApproval || e.approvalGate == nil {
		return false, nil
	}
	action := proposedActionFromPolicy(eval)
	reads := action.OnTargets(func(target hitl.NativePathTarget) bool { return !target.Write })
	if len(reads.Invocation.NativePathTargets) == 0 {
		return false, nil
	}
	asked, err := e.approvalGate.Evaluate(ctx, reads)
	if err != nil || !asked.Required() {
		return false, err
	}
	other, err := e.approvalGate.Evaluate(ctx, action.OnTargets(func(hitl.NativePathTarget) bool { return false }))
	if err != nil || !other.Required() {
		return err == nil, err
	}
	return len(asked.FileAccess) > len(other.FileAccess) ||
		slices.ContainsFunc(asked.Decision.Gates(), func(g api.ApprovalGate) bool { return !slices.Contains(other.Decision.Gates(), g) }) ||
		slices.ContainsFunc(asked.MatchedRules, func(r hitl.ApprovalRuleMatch) bool { return !slices.Contains(other.MatchedRules, r) }), nil
}
