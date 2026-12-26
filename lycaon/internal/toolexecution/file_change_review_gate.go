package toolexecution

import (
	"context"
	"fmt"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// ContentReview reports whether a review rule asks about one prepared change.
type ContentReview func(ctx context.Context, change tools.FileChange, tc tools.ToolContext) bool

// SetContentReview supplies the review rules every prepared change is held to.
func (e *Boundary) SetContentReview(review ContentReview) {
	if e != nil {
		e.contentReview = review
	}
}

// contentReviewPath returns the first change a review rule asks about and the
// person has not approved in this invocation.
func (e *Boundary) contentReviewPath(ctx context.Context, changes []tools.FileChange, tc tools.ToolContext) (string, bool) {
	if e.contentReview == nil {
		return "", false
	}
	for _, change := range changes {
		if !tc.AuthoredContentApproved(change) && e.contentReview(ctx, change, tc) {
			return change.Preview.Path, true
		}
	}
	return "", false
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
			if tc.ConsumeContentApproval(changes) {
				return nil
			}
			if path, asks := e.contentReviewPath(ctx, changes, tc); asks {
				return &toolrejection.ToolReject{Code: policycode.FileChangeApprovalUnavailable, Data: map[string]any{"path": path}}
			}
			return nil
		}
		confReq := e.actionConfineRequest(ctx, tc)
		action := hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				NativeInputs: tc.Invocation.NativeInputs,
				// Command and entry-tool rules judge the stage that made these changes.
				BoundStages:        toolcontract.CloneExecutionStages(tc.Invocation.NativeStages),
				Tool:               tool,
				EntryTool:          tc.Invocation.EntryTool,
				CatalogOperation:   hitl.CatalogOperationFor(tc.Invocation.NativeOperation),
				Args:               args,
				ApprovedFileAccess: append([]pathgrant.Path(nil), tc.Files.ApprovedFileAccess...),
				ActionID:           tc.EffectActionID(),
			},
			Scope: hitl.ActionScope{
				ProjectID:          tc.Identity.ProjectID,
				ProjectDir:         tc.ActiveRootPath(),
				SessionID:          tc.Identity.SessionID,
				RootSessionID:      tc.ChatSessionID(),
				SessionScratchRoot: tc.Host.SessionScratchDir,
				SessionOutputRoot:  tc.Host.SessionOutputDir,
				GrantedWriteRoots:  append([]string(nil), confReq.GrantedWriteRoots...),
			},
			Execution: hitl.ActionExecution{
				Contained: hitl.ContainedForRequest(confReq),
			},
		}
		files, policies := map[string]bool{}, map[string]bool{}
		for _, change := range changes {
			action.Mutations.RecoveryLoss = action.Mutations.RecoveryLoss || change.RecoveryLoss
			for _, path := range []string{change.Path, change.FromPath} {
				if path != "" && !files[path] {
					files[path] = true
					action.Invocation.Files = append(action.Invocation.Files, path)
					action.Invocation.NativePathTargets = append(action.Invocation.NativePathTargets, hitl.NativePathTarget{Path: path, Write: true, Edits: path == change.Path && change.EditsExisting()})
					action.Invocation.ResolvedFiles = append(action.Invocation.ResolvedFiles, fspath.CanonicalPath(path))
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
		result, err := e.Approvals.approvalGate.Evaluate(ctx, action)
		if err != nil {
			return err
		}
		if result != nil && result.Denied {
			return &toolrejection.ToolReject{Code: result.DenyCode, Data: map[string]any{"path": result.DenySubject, "tool": tool}}
		}
		// One answer for these exact bytes satisfies the approval rules and the
		// content review.
		if tc.ConsumeContentApproval(changes) {
			return nil
		}
		path, reviewed := e.contentReviewPath(ctx, changes, tc)
		if !reviewed && !result.Required() {
			return nil
		}
		if e.Approvals.checkpointMgr == nil {
			return fmt.Errorf("file change approval checkpoints not configured")
		}
		if !result.Required() {
			return e.Approvals.awaitContentReview(ctx, action, args, tc, path)
		}
		if reviewed {
			both := *result
			both.Decision = gate.WithContentReview(result.Decision, path)
			result = &both
		}
		_, err = e.Approvals.awaitActionApproval(ctx, action, args, tc, result)
		return err
	}
}
