package toolexecution

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func (e *Boundary) fileChangeReviewer(tool string, args map[string]any, tc tools.ToolContext) tools.FileChangeReviewer {
	var classifyOnce sync.Once
	var classifyPolicy func(string) (hitl.AgentPolicyTarget, bool)
	policyTarget := func(path string) (hitl.AgentPolicyTarget, bool) {
		classifyOnce.Do(func() {
			classifyPolicy = hitl.AgentPolicyTargetClassifier(tools.HostWriteRoot(tc), tools.ConfineRootsForAction(tc)...)
		})
		return classifyPolicy(path)
	}
	var ruled ruledReviews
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
		tc := tc
		e.readPathGrants(&tc)
		confReq := e.actionConfineRequest(ctx, tc)
		action := hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				NativeInputs: tc.Invocation.NativeInputs,
				// Command and entry-tool rules judge the stage that made these changes.
				BoundStages:        toolcontract.CloneExecutionStages(tc.Invocation.NativeStages),
				Tool:               tool,
				ActionEntry:        tc.Invocation.ActionEntry,
				Args:               args,
				ApprovedFileAccess: append([]pathgrant.Path(nil), tc.Files.ApprovedFileAccess...),
				ActionID:           tc.EffectActionID(),
			},
			Scope:   tc.ApprovalScope(confReq.GrantedWriteRoots...),
			Sockets: callSockets(tc),
			Egress:  callEgress(tc),
			Execution: hitl.ActionExecution{
				Contained:                       hitl.ContainedForRequest(confReq),
				AuthorizedExecutionCapabilities: tc.AuthorizedExecutionCapabilities(args, confReq),
			},
		}
		files, policies := map[string]bool{}, map[string]bool{}
		for _, change := range changes {
			action.Mutations.RecoveryLoss = action.Mutations.RecoveryLoss || change.RecoveryLoss
			// A copy only reads the file it comes from.
			copies := change.Preview.Operation == string(api.SourceChangeOpCreate)
			// The file that exists comes first, so a refusal names it when a rule
			// covers both places.
			for _, path := range []string{change.FromPath, change.Path} {
				if path != "" && !files[path] {
					files[path] = true
					action.Invocation.Files = append(action.Invocation.Files, path)
					action.Invocation.NativePathTargets = append(action.Invocation.NativePathTargets, hitl.NativePathTarget{Path: path, Write: path == change.Path || !copies})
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
		if op := tc.Invocation.NativeOperation; op != nil {
			action.Invocation.NativeCommand = op.Command()
		}
		call, _ := ctx.Value(callApprovalsKey{}).(*callApprovals)
		closed := pathrule.Close(confReq.PathRules)
		action.Invocation.CurrentActionReview = ruled.extend(call.wholeCallReview(action), action, closed)
		result, err := e.Approvals.approvalGate.Evaluate(ctx, action)
		if err != nil {
			return err
		}
		if result != nil && result.Denied {
			return &toolrejection.ToolReject{Code: result.DenyCode, Data: denyRejectData(platform.PolicyContext{ToolName: tool, ProfileID: tc.Identity.Agent}, result)}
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
		if _, err = e.Approvals.awaitActionApproval(ctx, action, args, tc, result); err == nil {
			ruled.record(action, closed, result)
		}
		return err
	}
}

// ruledReviews are the approvals one call got for files under a path rule. A
// later step of the call that changes the same files is not asked about again.
type ruledReviews struct {
	mu       sync.Mutex
	approved map[string]*hitl.ApprovalResult
}

func (r *ruledReviews) record(action hitl.ProposedAction, closed *pathrule.Closed, result *hitl.ApprovalResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, path := range action.Invocation.Files {
		if _, held := closed.At(path, pathrule.Write); held {
			if r.approved == nil {
				r.approved = map[string]*hitl.ApprovalResult{}
			}
			r.approved[path] = result
		}
	}
}

// extend adds to review what the person approved for the files of action. A
// file under a rule that was not on an earlier card leaves review as it is.
func (r *ruledReviews) extend(review *hitl.CurrentActionReview, action hitl.ProposedAction, closed *pathrule.Closed) *hitl.CurrentActionReview {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.approved) == 0 {
		return review
	}
	held := false
	extended := hitl.CurrentActionReview{SessionID: action.Scope.SessionID, ActionID: action.Invocation.ActionID, ActionKey: hitl.ActionKeyForCurrentReview(action)}
	if review != nil {
		extended = *review
	}
	for _, path := range action.Invocation.Files {
		if _, closedHere := closed.At(path, pathrule.Write); !closedHere {
			continue
		}
		answered := false
		// An approved folder was approved with what is in it. A rule that holds
		// for path alone is not among its rules, so the gate still asks.
		for place := path; ; place = filepath.Dir(place) {
			if approval := r.approved[place]; approval != nil {
				answered = true
				for _, rule := range approval.MatchedRules {
					if rule.Category == string(hitl.ApprovalGrantCategoryPath) {
						extended.MatchedRules = append(slices.Clip(extended.MatchedRules), rule)
					}
				}
				extended.Cited = append(slices.Clip(extended.Cited), approval.Decision.Cited...)
				extended.ReasonSegments = append(slices.Clip(extended.ReasonSegments), approval.Decision.ReasonSegments()...)
			}
			if place == filepath.Dir(place) {
				break
			}
		}
		if !answered {
			return review
		}
		held = true
	}
	if !held {
		return review
	}
	return &extended
}
