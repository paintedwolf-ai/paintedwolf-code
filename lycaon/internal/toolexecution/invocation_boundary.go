package toolexecution

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// applyPreInvokeBoundary prepares and reviews confinement.
func (e *Executor) applyPreInvokeBoundary(
	ctx context.Context,
	tool, profileID string,
	args map[string]any,
	tc tools.ToolContext,
) (map[string]any, tools.ToolContext, bool, error) {
	var err error
	// Stamp SOCKS injection before building confinement requests.
	if socks, reject := capabilityrequest.ParseSocksProxyArg(args); reject != nil {
		return nil, tc, false, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, reject)
	} else if socks {
		tc.Local.SocksProxyEnv = true
	}
	e.Records.bind(tool, args, &tc)
	tc.Host.ExecutableAlternates = e.Network.execAlternates
	var hostResourceResolution *hostresources.ActionResolution
	args, hostResourceResolution, err = e.Network.expandHostResourceConnections(ctx, tool, args, tc)
	if err != nil {
		return nil, tc, false, err
	}
	applyHostResourceResolution(&tc, hostResourceResolution)
	// Refuse retired unquoted @scratch operands before package preflight,
	// worker branch claims, native-operation dispatch, approval, or any effect.
	if err := e.Boundary.rejectRetiredScratchOperands(ctx, tool, profileID, args); err != nil {
		return nil, tc, false, err
	}
	// Refuse programs that expand a folder variable retired in this engine run
	// before package preflight, worker branch claims, approval, or any effect.
	if err := e.Boundary.rejectRetiredFolderVariables(ctx, tool, profileID, args, tc); err != nil {
		return nil, tc, false, err
	}
	// Pre-run readers inspect proven folder-variable values as data while the
	// executable command source stays intact for the evaluator.
	inspectArgs := e.Boundary.inspectionArgsForFolderVariables(ctx, tool, args, tc)
	if err := e.Boundary.preflightPackageExecution(ctx, tool, profileID, inspectArgs, &tc); err != nil {
		return nil, tc, false, err
	}
	if err := e.Boundary.rejectPackageBoundaryWidening(ctx, tool, profileID, inspectArgs, tc); err != nil {
		return nil, tc, false, err
	}
	// A call that runs on the worker's private branch claims it before anything
	// reads the tree, so expansion and every review see where it runs.
	tc, err = e.prepareWorkerBranch(ctx, tool, profileID, args, tc)
	if err != nil {
		return nil, tc, false, err
	}
	// Scratch addresses and globs expand once, before secret resolution and
	// every card, so each card and the executed argv carry the same arguments.
	if tc.Invocation.NativeOperation == nil {
		args, err = e.Boundary.expandCommandOperands(ctx, tool, profileID, args, &tc)
		if err != nil {
			return nil, tc, false, err
		}
	}
	if tc.Invocation.NativeOperation != nil && tc.Invocation.NativeReview == nil {
		return nil, tc, false, fmt.Errorf("native operation requires retained exact review lifetime")
	}
	if tc.Invocation.NativeReview != nil {
		args, tc.Invocation.NativeInputs, err = tc.Invocation.NativeReview.Freeze(ctx, tool, args)
		if err != nil {
			return nil, tc, false, err
		}
	}
	// Recompute inspection args after branch/operand preparation so readers see
	// worker branch paths and expanded session operands, without mutating args.
	inspectArgs = e.Boundary.inspectionArgsForFolderVariables(ctx, tool, args, tc)
	// Capture one immutable version for both review and execution; cards retain references.
	// Deferred managed-write sinks (sed / yq) resolve privately after admission, target,
	// grant, revision, and sink validation all succeed. An owner that only places
	// secrets never has their values: whatever takes its output resolves them.
	var secrets *secretcap.Resolution
	if tc.Invocation.DeferredManagedWrite != nil || tc.Invocation.PlacesSecrets {
		secrets = &secretcap.Resolution{Arguments: inspectArgs}
	} else {
		var resolveErr error
		secrets, resolveErr = e.Secrets.resolveSecretReferences(ctx, tool, inspectArgs, tc)
		if resolveErr != nil {
			return nil, tc, false, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, secretReferenceReject(resolveErr))
		}
	}
	tc.Effects.Secrets = secrets
	ctx = secretcap.WithResolution(ctx, secrets)
	if tc.Invocation.Contract.SecretReferenceSurface.IsFile() {
		if misplaced := secrets.Misplaced(args, tc.Invocation.TextPlace); misplaced != nil {
			return nil, tc, false, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, misplacedSecretReject(tool, misplaced))
		}
	}
	request, reject := capabilityrequest.ParseCapabilityRequest(args)
	if reject != nil {
		return nil, tc, false, reject
	}
	if request != nil {
		tc.Execution.ProcessControl, tc.Execution.CredentialStore, tc.Execution.HostExecution = request.ProcessControl, request.CredentialStore, request.HostExecution
	}
	ctx = egressgate.WithReviewedRecipients(ctx)
	ctx, err = reviewPreInvokeApprovals(e, ctx, tool, profileID, args, inspectArgs, tc, request, true)
	if err != nil {
		return nil, tc, false, err
	}
	if err := e.Boundary.preflightFileAccess(ctx, tool, inspectArgs, &tc); err != nil {
		return nil, tc, false, err
	}
	if e.Boundary.sessionReadOverlay != nil {
		tc.Files.SessionReadPaths = append([]string(nil), e.Boundary.sessionReadOverlay(ctx, tc.Identity.SessionID, tc.Identity.ParentSessionID)...)
	}
	if request != nil && len(request.ReadPaths) > 0 {
		tc.Files.SessionReadPaths = appendUniqueReadPaths(tc.Files.SessionReadPaths, request.ReadPaths)
	}
	socketPreflight, err := e.Capabilities.preflightSocketCapability(ctx, tool, args, tc)
	if err != nil {
		return nil, tc, false, err
	}
	applySocketPreflight(e.Capabilities, &tc, socketPreflight)
	tc.Local.AuthzRecorder = e.Approvals.authzRecorder
	directPreflight, err := e.Capabilities.preflightDirectIPCapability(
		ctx,
		tool,
		args,
		tc,
		socketPreflight != nil && socketPreflight.ApprovalSatisfied,
	)
	if err != nil {
		return nil, tc, false, err
	}
	applyDirectIPPreflight(e.Capabilities, &tc, directPreflight, args)
	// Live leases first, then combined or single-axis preflight.
	e.Boundary.applySessionListenGrant(ctx, &tc)
	e.Boundary.applySessionLoopbackGrant(ctx, &tc)
	listenPreflight, connectPreflight, err := e.Capabilities.preflightLocalNetworkCapability(ctx, tool, args, tc)
	if err != nil {
		return nil, tc, false, err
	}
	applyLocalNetworkPreflight(&tc, listenPreflight, connectPreflight)
	e.Capabilities.noteLocalListenConflicts(ctx, &tc, listenPreflight, args)
	if err := e.Process.preflightExecutionCapability(ctx, tool, inspectArgs, &tc); err != nil {
		return nil, tc, false, err
	}
	if permission, ok := ctx.Value(capabilityReviewSecretKey{}).(*hitl.SecretPermission); ok {
		approveSecretPermission(tc.Effects.Secrets, permission)
	}
	// Policy, native path resolution, and execution share one request.
	if e.Boundary.pathGrantsSource != nil {
		tc.Files.PathGrantsSource = e.Boundary.pathGrantsSource
	}
	e.Boundary.readPathGrants(&tc)
	e.Boundary.readPathRules(ctx, &tc)
	if err := e.Process.reviewChangedLaunch(ctx, tool, inspectArgs, &tc); err != nil {
		return nil, tc, false, err
	}
	confReq := e.Boundary.actionConfineRequest(ctx, tc)
	tc.Files.GrantedWriteRoots = append([]string(nil), confReq.GrantedWriteRoots...)
	tc.Files.StandingWriteRoots = e.Boundary.standingWriteRoots(ctx, tc)
	if socketPreflight != nil && socketPreflight.ReviewedApproval != nil {
		tc.Files.ApprovedFileAccess = append(tc.Files.ApprovedFileAccess, socketPreflight.ReviewedApproval.FileAccess...)
		tc.RecordCurrentActionReview(args, confReq, socketPreflight.ReviewedAction, socketPreflight.ReviewedApproval)
	}
	if directPreflight != nil && directPreflight.ReviewedApproval != nil {
		tc.Files.ApprovedFileAccess = append(tc.Files.ApprovedFileAccess, directPreflight.ReviewedApproval.FileAccess...)
		tc.RecordCurrentActionReview(args, confReq, directPreflight.ReviewedAction, directPreflight.ReviewedApproval)
	}
	boundaryApproved := (socketPreflight != nil && socketPreflight.ApprovalSatisfied) ||
		(directPreflight != nil && directPreflight.ApprovalSatisfied) ||
		tc.Direct.DirectIPAuthorized ||
		len(tc.Socket.AuthorizedSocketDigests) > 0 ||
		tc.HasExecutionApproval()
	// Socket/direct outer actions reach profile policy.Evaluate with BoundaryApprovalSatisfied via applyPreInvokePolicy.
	if _, err := e.applyPreInvokePolicy(ctx, tool, profileID, inspectArgs, &tc, confReq, boundaryApproved); err != nil {
		return nil, tc, boundaryApproved, err
	}
	if err := e.Boundary.openNamedPlaces(ctx, tool, args, inspectArgs, &tc, confReq); err != nil {
		return nil, tc, boundaryApproved, err
	}
	return args, tc, boundaryApproved, nil
}

// ReviewProgramCallCapabilities reviews a command program call's declared
// capability_request once before the program starts, populating tc with the
// approved grants so individual pipeline steps never re-ask for them.
func (e *Executor) ReviewProgramCallCapabilities(
	ctx context.Context,
	tool, profileID string,
	args map[string]any,
	tc tools.ToolContext,
) (context.Context, map[string]any, tools.ToolContext, error) {
	if e == nil {
		return ctx, args, tc, nil
	}
	if strings.TrimSpace(tc.Invocation.Contract.Owner) == "" {
		if def, ok := e.definitionFor(tool); ok {
			tc.Invocation.Contract = def.Contract
		} else if contract, ok := toolcontract.Lookup(tool); ok {
			tc.Invocation.Contract = contract
		}
	}
	ctx = egressgate.WithReviewedRecipients(ctx)
	if socks, reject := capabilityrequest.ParseSocksProxyArg(args); reject != nil {
		return ctx, nil, tc, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, reject)
	} else if socks {
		tc.Local.SocksProxyEnv = true
	}
	e.Records.bind(tool, args, &tc)
	tc.Host.ExecutableAlternates = e.Network.execAlternates
	var hostResourceResolution *hostresources.ActionResolution
	var err error
	args, hostResourceResolution, err = e.Network.expandHostResourceConnections(ctx, tool, args, tc)
	if err != nil {
		return ctx, nil, tc, err
	}
	applyHostResourceResolution(&tc, hostResourceResolution)
	request, reject := capabilityrequest.ParseCapabilityRequest(args)
	if reject != nil {
		return ctx, nil, tc, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, reject)
	}
	inspectArgs := e.Boundary.inspectionArgsForFolderVariables(ctx, tool, args, tc)
	if request != nil {
		tc.Execution.ProcessControl, tc.Execution.CredentialStore, tc.Execution.HostExecution = request.ProcessControl, request.CredentialStore, request.HostExecution
	}
	ctx, _ = withCallApprovals(ctx, tc)
	ctx, err = reviewPreInvokeApprovals(e, ctx, tool, profileID, args, inspectArgs, tc, request, true)
	if err != nil {
		return ctx, nil, tc, err
	}
	if request == nil {
		return ctx, args, tc, nil
	}
	if err := e.Boundary.preflightFileAccess(ctx, tool, inspectArgs, &tc); err != nil {
		return ctx, nil, tc, err
	}
	if e.Boundary.sessionReadOverlay != nil {
		tc.Files.SessionReadPaths = append([]string(nil), e.Boundary.sessionReadOverlay(ctx, tc.Identity.SessionID, tc.Identity.ParentSessionID)...)
	}
	if request != nil && len(request.ReadPaths) > 0 {
		tc.Files.SessionReadPaths = appendUniqueReadPaths(tc.Files.SessionReadPaths, request.ReadPaths)
	}
	socketPreflight, err := e.Capabilities.preflightSocketCapability(ctx, tool, args, tc)
	if err != nil {
		return ctx, nil, tc, err
	}
	applySocketPreflight(e.Capabilities, &tc, socketPreflight)
	tc.Local.AuthzRecorder = e.Approvals.authzRecorder
	directPreflight, err := e.Capabilities.preflightDirectIPCapability(
		ctx,
		tool,
		args,
		tc,
		socketPreflight != nil && socketPreflight.ApprovalSatisfied,
	)
	if err != nil {
		return ctx, nil, tc, err
	}
	applyDirectIPPreflight(e.Capabilities, &tc, directPreflight, args)
	e.Boundary.applySessionListenGrant(ctx, &tc)
	e.Boundary.applySessionLoopbackGrant(ctx, &tc)
	listenPreflight, connectPreflight, err := e.Capabilities.preflightLocalNetworkCapability(ctx, tool, args, tc)
	if err != nil {
		return ctx, nil, tc, err
	}
	applyLocalNetworkPreflight(&tc, listenPreflight, connectPreflight)
	e.Capabilities.noteLocalListenConflicts(ctx, &tc, listenPreflight, args)
	if err := e.Process.preflightExecutionCapability(ctx, tool, inspectArgs, &tc); err != nil {
		return ctx, nil, tc, err
	}
	e.Boundary.readPathRules(ctx, &tc)
	confReq := e.Boundary.actionConfineRequest(ctx, tc)
	tc.Files.GrantedWriteRoots = append([]string(nil), confReq.GrantedWriteRoots...)
	tc.Files.StandingWriteRoots = e.Boundary.standingWriteRoots(ctx, tc)
	return ctx, args, tc, nil
}

func applyHostResourceResolution(tc *tools.ToolContext, resolution *hostresources.ActionResolution) {
	if resolution == nil {
		return
	}
	tc.Host.HostResources = sortedHostResourceIDs(resolution.States)
	tc.Host.HostResourceFamilies = append([]string(nil), resolution.Families...)
	tc.Host.HostResourceAsk = append([]string(nil), resolution.Ask...)
	tc.Host.HostResourcePathExtra = append([]string(nil), resolution.PathExtra...)
	tc.Host.HostResourceEnv = append([]string(nil), resolution.ClientEnv...)
	tc.Host.RealizationWriteRoots = append([]string(nil), resolution.WriteRoots...)
	tc.Host.RealizationSockets = realizationSocketTargets(resolution)
}

// applyPreInvokePolicy evaluates policy constraints, file access checkpoints, and human approval.
func (e *Executor) applyPreInvokePolicy(
	ctx context.Context,
	tool, profileID string,
	args map[string]any,
	tc *tools.ToolContext,
	confReq confine.Request,
	boundaryApprovalSatisfied bool,
) (map[string]any, error) {
	if e.Metadata.policy == nil {
		return args, nil
	}
	ctx = withReviewedNativeControlPlaneReads(ctx, *tc)
	// A card approves what it showed: the command as a whole, and each stage
	// whose words were known then.
	call, _ := ctx.Value(callApprovalsKey{}).(*callApprovals)
	reachedAction := reachedActionKey(e.Boundary.preInvokePolicyContext(tool, profileID, args, *tc, confReq))
	if approvals, final := call.covering(*tc, reachedAction); len(approvals) > 0 {
		for _, approval := range approvals {
			tc.Files.ApprovedFileAccess = append(slices.Clone(tc.Files.ApprovedFileAccess), approval.FileAccess...)
			confReq = e.Boundary.approvedConfineRequest(ctx, *tc, confReq)
			priorEval := e.Boundary.preInvokePolicyContext(tool, profileID, args, *tc, confReq)
			tc.RecordCurrentActionReview(args, confReq, proposedActionFromPolicy(priorEval), approval)
		}
		tc.Execution.AcceptOwnRevisions(ctx)
		if final != nil {
			priorEval := e.Boundary.preInvokePolicyContext(tool, profileID, args, *tc, confReq)
			recordAuthorizedCheckpoint(ctx, proposedActionFromPolicy(priorEval), final)
		}
	}
	if output := tc.Files.OutputApproval; output != nil && output.ExecutionID == tc.Invocation.ID {
		confReq = e.Boundary.approvedConfineRequest(ctx, *tc, confReq)
		priorEval := e.Boundary.preInvokePolicyContext(tool, profileID, args, *tc, confReq)
		tc.RecordCurrentActionReview(args, confReq, proposedActionFromPolicy(priorEval), output.Shown)
	}
	act := &policyAct{tool: tool, profileID: profileID, args: args, tc: tc, confine: confReq, boundaryApprovalSatisfied: boundaryApprovalSatisfied}
	if err := e.Boundary.judge(ctx, act); err != nil {
		return nil, err
	}
	// A stop whose programs have all ended does nothing, so it asks nothing.
	if lines, stop := commandprogram.StopTargetLines(args); stop && len(lines) == 0 {
		return args, nil
	}
	decision := act.decision
	changesFiles := tc.Invocation.Contract.ChangesFiles()
	needsGate := len(tc.Files.PolicyWriteGrants) != 0 || changesFiles && decision.RequiresApproval
	needsCheckpoint := needsGate || decision.RequiresApproval && !toolcontract.IsClass(tool, toolcontract.ClassProcessControl)
	if needsGate && e.Approvals.approvalGate == nil || needsCheckpoint && e.Approvals.checkpointMgr == nil {
		return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, &toolrejection.ToolReject{Code: policycode.SandboxApprovalUnavailable, BeforeEffect: true})
	}
	capture, _ := ctx.Value(preInvokeToolPolicyCaptureKey{}).(*toolPolicyCapture)
	// A file change is asked when it is prepared, with its content. What the
	// action reads is opened before that, so such an action asks first.
	asksToRead := decision.RequiresApproval && decision.Approval != nil && decision.Approval.Decision.ReadsFile()
	unlisted, state := e.Boundary.asksAboutUnlistedFiles(ctx, tool, args, *tc, decision.Approval)
	if changesFiles && !asksToRead || unlisted {
		if capture != nil && decision.RequiresApproval {
			capture.change = decision.Approval
		}
		if state {
			tc.Files.FolderQuestion = tools.NewFolderQuestion(e.Boundary.folderQuestion(tool, args, *tc, decision.Approval))
		}
		if decision.Approval != nil {
			tc.Files.PreparedFileAccess = append([]pathgrant.Path(nil), decision.Approval.FileAccess...)
		} else if !boundaryApprovalSatisfied {
			tc.Files.PreparedFileAccess = nil
		}
		return args, nil
	}
	// A host process listing is reviewed inside its owner.
	if toolcontract.IsClass(tool, toolcontract.ClassProcessControl) {
		return args, nil
	}
	if decision.RequiresApproval {
		if refusal := unanswerableWrite(tool, args, *tc); refusal != nil {
			return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, toolrejection.AsToolReject(refusal))
		}
	}
	if capture != nil && decision.RequiresApproval {
		capture.approval = decision.Approval
	}
	asked := false
	err := e.Boundary.reviewUntilSettled(ctx, []*policyAct{act}, func(ctx context.Context, _ []*policyAct) (bool, error) {
		approval := act.decision.Approval
		if capture == nil && approval != nil {
			approval.FurtherStages = call.furtherStages(*tc, act.args, approval)
		}
		// A stage that its own card left open asks again: what the card showed
		// has changed, and it is no further stage of itself.
		if !asked && call.coversFurther(approval) {
			return true, nil
		}
		answered := func() {}
		if approval != nil && len(hitl.ProgramReads(proposedActionFromPolicy(act.eval), approval.Decision)) > 0 {
			var err error
			if answered, err = tc.Files.ProgramReads.Ask(ctx); err != nil {
				return false, err
			}
			if tc.Files.AdoptProgramReads("", tc.ReadUse()) {
				answered()
				act.confine = e.Boundary.approvedConfineRequest(ctx, *tc, act.confine)
				return false, nil
			}
		}
		if !asked {
			recordAuthorityRequirement(ctx, tool, hitl.GrantKey(proposedActionFromPolicy(act.eval)).String(), "")
			asked = true
		}
		runArgs, err := e.Approvals.awaitApproval(ctx, tool, act.args, tc, approval, act.confine)
		answered()
		if err != nil {
			return false, err
		}
		act.args = runArgs
		call.addReached(reachedAction, approval)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return act.args, nil
}

// asksAboutUnlistedFiles reports a question of path rules alone about an
// operation that changes a folder, whose files it works out and asks about
// itself. A card about the folder could not say which of its files change, and
// one about files the command names could not say what the folder gets. state
// reports a rule that also covers the repository's own state, which changes even
// when no file does.
func (e *Boundary) asksAboutUnlistedFiles(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext, approval *hitl.ApprovalResult) (unlisted, state bool) {
	op := tc.Invocation.NativeOperation
	if op == nil || !op.ReviewsEachFile() || !approval.Required() || approval.Decision == nil || approval.Denied ||
		slices.ContainsFunc(approval.Decision.Gates(), func(reason api.ApprovalGate) bool { return reason != api.GateUserRule }) ||
		slices.ContainsFunc(approval.MatchedRules, func(match hitl.ApprovalRuleMatch) bool {
			return match.Category != string(hitl.ApprovalGrantCategoryPath)
		}) {
		return false, false
	}
	confReq := e.actionConfineRequest(ctx, tc)
	holds := e.Approvals.approvalGate.ReadHolds(ctx, callAction(tool, args, tc, confReq))
	changes := changedPaths(tool, args, tc)
	folders := slices.ContainsFunc(changes, func(change string) bool { return fspath.Revision(change) == fspath.FolderRevision })
	for _, fact := range approval.Decision.Cited {
		if fact.Key != gate.FactKeyFilePath {
			continue
		}
		if !slices.ContainsFunc(changes, func(change string) bool { return confine.PathAtOrUnder(fact.Value, change) }) {
			return false, false
		}
		if fspath.Revision(fact.Value) != fspath.FolderRevision {
			continue
		}
		repo, err := gitrepo.Discover(fact.Value)
		if err != nil {
			return false, false
		}
		// A rule about the state alone is another question than one about files.
		ruled := func(dir string) string {
			path := filepath.Join(dir, "HEAD")
			held, _ := holds.Of(hitl.FoundFile{Path: path, Named: path})
			return held.Rule
		}
		if rule := ruled(repo.GitDir); rule != "" {
			if rule != ruled(repo.Root) {
				return false, false
			}
			state = true
		}
	}
	return folders, state && folders
}

// folderQuestion asks what approval says about the folder a call changes.
func (e *Boundary) folderQuestion(tool string, args map[string]any, tc tools.ToolContext, approval *hitl.ApprovalResult) func(context.Context) error {
	return func(ctx context.Context) error {
		action := callAction(tool, args, tc, e.actionConfineRequest(ctx, tc))
		_, err := e.Approvals.awaitActionApproval(ctx, action, args, tc, approval)
		return err
	}
}

// reachedActionKey is the exact action of a program's stage in its directory.
func reachedActionKey(eval platform.PolicyContext) string {
	if eval.NativeOperation == nil {
		return ""
	}
	key := hitl.ActionKeyForCurrentReview(proposedActionFromPolicy(eval))
	if key == "" {
		return ""
	}
	return "action\x00" + key + "\x00" + eval.NativeOperation.Invocation().Scope.Directory
}

// policyAct is one act that the policy judges: a tool call, or a record write,
// whose tool is then the name of its operation. Its context keeps what a person has reviewed.
type policyAct struct {
	tool, profileID           string
	args                      map[string]any
	tc                        *tools.ToolContext
	confine                   confine.Request
	boundaryApprovalSatisfied bool
	// refused gives a refusal the form that the act's caller reports. It is nil
	// for a tool call.
	refused func(error) error
	// answered names the command that ran the act, once a person's answer about
	// that command holds for the act. A rule about both then counts as answered.
	answered string
	// renew brings the act to what it would do now and where. It is nil for a tool
	// call, whose arguments and folders stay the ones it was admitted with.
	renew func(context.Context, *policyAct) error

	eval     platform.PolicyContext
	decision *platform.PolicyDecision
	// settled is the action that a person approved without a reason to judge
	// again by.
	settled *string
}

func (a *policyAct) refuse(err error) error {
	if err == nil || a.refused == nil {
		return err
	}
	return a.refused(err)
}

// judge decides the act by the policy and the folders that hold now. What a
// person has reviewed counts as answered for the action that the person saw.
func (b *Boundary) judge(ctx context.Context, act *policyAct) error {
	if act.renew != nil {
		if err := act.renew(ctx, act); err != nil {
			return err
		}
	}
	act.eval = b.preInvokePolicyContext(act.tool, act.profileID, act.args, *act.tc, act.confine)
	act.eval.EntryTool = cmp.Or(act.eval.EntryTool, act.answered)
	if act.settled != nil && *act.settled == hitl.ActionKeyForCurrentReview(proposedActionFromPolicy(act.eval)) {
		return nil
	}
	act.eval.CurrentActionReview = act.tc.CurrentActionReview(act.args, act.confine)
	act.eval.BoundaryApprovalSatisfied = act.boundaryApprovalSatisfied
	act.eval.PolicyWritesReviewed = act.boundaryApprovalSatisfied &&
		act.tc.HasExecutionApproval() &&
		(act.confine.HostExecution || act.confine.ProcessControl || act.confine.CredentialStore)
	decision, err := b.Metadata.policy.Evaluate(ctx, act.eval)
	if err != nil {
		return err
	}
	if err := b.Approvals.checkPolicyDecision(ctx, act.eval, decision); err != nil {
		return act.refuse(err)
	}
	act.decision = decision
	return nil
}

// reviewUntilSettled asks about the judged acts that still need a person, and
// judges all of them again, until nothing is open. ask reports whether the open
// acts were answered; it returns false where an earlier answer opened files.
func (b *Boundary) reviewUntilSettled(ctx context.Context, acts []*policyAct, ask func(ctx context.Context, open []*policyAct) (bool, error)) error {
	for {
		open := slices.DeleteFunc(slices.Clone(acts), func(act *policyAct) bool { return !act.decision.RequiresApproval })
		if len(open) == 0 {
			return nil
		}
		answered, err := ask(ctx, open)
		if err != nil {
			return err
		}
		if answered {
			for _, act := range open {
				b.recordReview(ctx, act)
			}
		}
		for _, act := range acts {
			if err := b.judge(ctx, act); err != nil {
				return err
			}
		}
	}
}

// recordReview keeps what the person has just approved with the act, whose
// folders are still the ones that the person saw.
func (b *Boundary) recordReview(ctx context.Context, act *policyAct) {
	reviewed := act.decision.Approval
	if reviewed == nil {
		action := hitl.ActionKeyForCurrentReview(proposedActionFromPolicy(b.preInvokePolicyContext(act.tool, act.profileID, act.args, *act.tc, act.confine)))
		act.decision, act.settled = &platform.PolicyDecision{Allowed: true}, &action
		return
	}
	act.tc.Files.ApprovedFileAccess = append(slices.Clone(act.tc.Files.ApprovedFileAccess), reviewed.FileAccess...)
	b.readPathGrants(act.tc)
	// A record write has no boundary of its own.
	if act.renew == nil {
		act.confine = b.approvedConfineRequest(ctx, *act.tc, act.confine)
	}
	b.recordApproval(act, reviewed)
}

// recordApproval counts a person's approval as given for the act as it stands.
func (b *Boundary) recordApproval(act *policyAct, approval *hitl.ApprovalResult) {
	eval := b.preInvokePolicyContext(act.tool, act.profileID, act.args, *act.tc, act.confine)
	act.tc.RecordCurrentActionReview(act.args, act.confine, proposedActionFromPolicy(eval), approval)
}

// unanswerableWrite is the refusal that waits for one of the call's writes
// whatever a person answers, so no card offers that write. Git's own operations
// may change repository metadata.
func unanswerableWrite(tool string, args map[string]any, tc tools.ToolContext) error {
	native := tc.Invocation.NativeOperation
	if native == nil || native.Definition().ReadOnlyFacts().Contract.Owner == toolcontract.OwnerGit {
		return nil
	}
	for _, target := range nativePathTargetsFromArgs(tool, args, native) {
		if !target.Write {
			continue
		}
		if refusal := projectpaths.WriteRefusal(tc, target.Path); refusal != nil {
			return refusal
		}
	}
	return nil
}

// approvedConfineRequest is the boundary the action runs under once an approval
// opened its files, so the approval's receipt still matches at the launch and at
// the write. An execution permit already fixed its own boundary.
func (e *Boundary) approvedConfineRequest(ctx context.Context, tc tools.ToolContext, reviewed confine.Request) confine.Request {
	if tc.HasExecutionApproval() {
		return reviewed
	}
	return e.actionConfineRequest(ctx, tc)
}

func (b *Boundary) preflightFileAccess(ctx context.Context, tool string, args map[string]any, tc *tools.ToolContext) error {
	if err := b.preflightWriteRoot(ctx, tool, args, tc); err != nil {
		return err
	}
	if err := b.preflightReadPath(ctx, tool, args, tc); err != nil {
		return err
	}
	return b.preflightNativeControlPlaneReads(ctx, tool, args, tc)
}

// applySocketPreflight carries the socket preflight's authority into the call.
func applySocketPreflight(caps *Capabilities, tc *tools.ToolContext, preflight *socketCapabilityPreflightResult) {
	if preflight == nil {
		return
	}
	tc.Socket.SocketGrants = append([]confine.SocketGrant(nil), preflight.SocketGrants...)
	tc.Socket.DurableSocketGrants = append([]confine.SocketGrant(nil), preflight.DurableSocketGrants...)
	tc.Socket.AuthorizedSocketDigests = append([]string(nil), preflight.AuthorizedSocketDigests...)
	tc.Socket.SocketActionDigest = preflight.ActionDigest
	tc.Socket.SocketCapabilityRuntime = caps.socketRuntime
	tc.Socket.SocketAuthorizationSource = preflight.AuthorizationSource
	tc.Socket.SocketScopes = maps.Clone(preflight.SocketScopes)
}

// applyDirectIPPreflight carries the direct-network preflight into the call.
func applyDirectIPPreflight(caps *Capabilities, tc *tools.ToolContext, preflight *directIPCapabilityPreflightResult, args map[string]any) {
	if preflight == nil {
		return
	}
	tc.Direct.DirectIPRequested = preflight.Requested
	tc.Direct.DirectIPDeclared = append([]string(nil), preflight.Declared...)
	tc.Direct.DirectIPActionDigest = preflight.ActionDigest
	tc.Direct.DirectIPRequestDigest = preflight.RequestDigest
	tc.Direct.DirectIPConfineDigest = preflight.ConfineDigest
	tc.Direct.DirectIPAuthorized = preflight.Authorized
	tc.Direct.DirectIPCapabilityRuntime = caps.directIPRuntime
	tc.Direct.DirectIPLifecycle = caps.directIPLifecycle
	tc.Direct.DirectIPBackground = capabilityrequest.BoolArg(args, "background")
}

// applyLocalNetworkPreflight carries authorized local ports into the call.
func applyLocalNetworkPreflight(tc *tools.ToolContext, listen *tools.LocalListenResult, connect *tools.LoopbackConnectResult) {
	if listen != nil && listen.Authorized {
		tc.Local.LocalListenGranted = true
		tc.Local.LocalListenPorts = append([]uint16(nil), listen.Ports...)
	}
	if connect == nil || !connect.Authorized {
		return
	}
	if connect.RequiresOwnedListener {
		tc.Local.OwnedLoopbackPorts = append([]uint16(nil), connect.Ports...)
		return
	}
	tc.Local.LoopbackConnectGranted = true
	tc.Local.LoopbackConnectPorts = append([]uint16(nil), connect.Ports...)
}
