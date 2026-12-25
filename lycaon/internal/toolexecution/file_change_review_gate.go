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
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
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

// fileChangeReviews builds the review of prepared changes for one call, and the
// question whether a change needs a person at all.
func (e *Boundary) fileChangeReviews(tool string, args map[string]any, tc tools.ToolContext) (tools.FileChangeReviewer, tools.FileChangeAsks) {
	var classifyOnce sync.Once
	var classifyPolicy func(string) (hitl.AgentPolicyTarget, bool)
	policyTarget := func(path string) (hitl.AgentPolicyTarget, bool) {
		classifyOnce.Do(func() {
			classifyPolicy = hitl.AgentPolicyTargetClassifier(tools.HostWriteRoot(tc), tools.ConfineRootsForAction(tc)...)
		})
		return classifyPolicy(path)
	}
	// Answered changes join the call's record, so each is asked once whether it
	// was shown alone or with others.
	var recording sync.Mutex
	current := func() tools.ToolContext {
		recording.Lock()
		defer recording.Unlock()
		return tc
	}
	evaluate := func(ctx context.Context, changes []tools.FileChange) (hitl.ProposedAction, *hitl.ApprovalResult, error) {
		if e.Approvals.approvalGate == nil {
			return hitl.ProposedAction{}, nil, refuseUngatedChanges(ctx, changes, policyTarget)
		}
		confReq := e.actionConfineRequest(ctx, tc)
		action := callAction(tool, args, tc, confReq)
		files, policies := map[string]int{}, map[string]bool{}
		placer := tools.NewFilePlacer(tc)
		for _, change := range changes {
			action.Mutations.RecoveryLoss = action.Mutations.RecoveryLoss || change.RecoveryLoss
			for _, path := range []string{change.Path, change.FromPath} {
				if path == "" {
					continue
				}
				if at, seen := files[path]; seen {
					action.Invocation.NativePathTargets[at] = action.Invocation.NativePathTargets[at].And(change.Target(path))
				} else {
					files[path] = len(action.Invocation.Files)
					action.Invocation.Files = append(action.Invocation.Files, path)
					action.Invocation.NativePathTargets = append(action.Invocation.NativePathTargets, change.Target(path))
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
		reviewedAs(&action, args, current(), confReq)
		result, err := e.Approvals.approvalGate.Evaluate(ctx, action)
		if err == nil && result != nil && result.Denied {
			err = &toolrejection.ToolReject{Code: result.DenyCode, Data: map[string]any{"path": result.DenySubject, "tool": tool}}
		}
		return action, result, err
	}
	review := func(ctx context.Context, changes []tools.FileChange) error {
		action, result, err := evaluate(ctx, changes)
		if err != nil || !result.Required() || tc.ConsumeContentApproval(changes) {
			return err
		}
		if e.Approvals.checkpointMgr == nil {
			return fmt.Errorf("file change approval checkpoints not configured")
		}
		if _, err = e.Approvals.awaitActionApproval(ctx, action, args, tc, result); err != nil {
			return err
		}
		recording.Lock()
		defer recording.Unlock()
		tc.RecordCurrentActionReview(args, e.actionConfineRequest(ctx, tc), action, result)
		return nil
	}
	asks := func(ctx context.Context, change tools.FileChange) (bool, error) {
		_, result, err := evaluate(ctx, []tools.FileChange{change})
		return err == nil && result.Required(), err
	}
	return review, asks
}

// refuseUngatedChanges refuses what only a person can allow when no approval gate exists.
func refuseUngatedChanges(ctx context.Context, changes []tools.FileChange, policyTarget func(string) (hitl.AgentPolicyTarget, bool)) error {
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
