package toolexecution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type capabilityReviewRootsKey struct{}
type capabilityReviewSecretKey struct{}
type preInvokeToolPolicyApprovedKey struct{}
type preInvokeToolPolicyCaptureKey struct{}

// Secret targets remain available until every capability replays the held subject.
func approveCapabilitySecretPermission(ctx context.Context, tc tools.ToolContext, permission *hitl.SecretPermission) {
	if !hitl.HasPreparedApprovalAnswers(ctx) {
		approveSecretPermission(tc.Effects.Secrets, permission)
	}
}

// preInvokeToolPolicyApproved is one command's part of the call's card. nodes
// places the command in the submitted source; the entry's own part has none.
type preInvokeToolPolicyApproved struct {
	tool     string
	nodes    []string
	final    *hitl.CheckpointResponse
	approval *hitl.ApprovalResult
}

// shownTo returns what the card showed for the command now starting. Its reasons
// hold for the whole call, the files it named only for the command naming them.
func (p preInvokeToolPolicyApproved) shownTo(tool string, tc tools.ToolContext) *hitl.ApprovalResult {
	if p.isAbout(tool, tc) {
		return p.approval
	}
	approval := *p.approval
	approval.Shown.Files = nil
	return &approval
}

// shownToRedirect returns what the card showed for an input redirect or
// sourced script. The entry command's card carries the static redirect files
// shown at preflight, so those files stay visible to the redirect check.
func (p preInvokeToolPolicyApproved) shownToRedirect(tool string, tc tools.ToolContext) *hitl.ApprovalResult {
	if p.isAbout(tool, tc) || (len(p.nodes) == 0 && p.tool == toolcontract.ToolCommand) {
		return p.approval
	}
	return p.shownTo(tool, tc)
}

func (p preInvokeToolPolicyApproved) isAbout(tool string, tc tools.ToolContext) bool {
	op := tc.Invocation.NativeOperation
	if op == nil {
		return tool == p.tool && len(p.nodes) == 0
	}
	in := op.Invocation()
	return in.SourceUnitID == commandprogram.SubmittedSourceUnit && slices.Contains(p.nodes, in.Identity.NodeID)
}

// accessFor returns the file access this part of the card gives the command now
// starting. Another command takes over only the reading that the card named,
// through the program's reads.
func (p preInvokeToolPolicyApproved) accessFor(tool string, tc tools.ToolContext) []pathgrant.Path {
	if p.isAbout(tool, tc) {
		return p.approval.FileAccess
	}
	op := tc.Invocation.NativeOperation
	if op == nil || len(p.nodes) > 0 || op.ReadUse().MaySend {
		return nil
	}
	if !op.OnlyReads() {
		return p.approval.FileAccess
	}
	return slices.DeleteFunc(slices.Clone(p.approval.FileAccess), func(access pathgrant.Path) bool {
		return access.Access != pathgrant.AccessRead
	})
}

// namedFiles records the files a command's own words can name, as they are while
// its card is still being prepared. A command with a word known only when it is
// reached names none, and what it changes is asked then.
func namedFiles(op commandprogram.ResolvedNativeOperation, tc tools.ToolContext) []hitl.ShownFile {
	if op.Dynamic || len(op.Argv) == 0 {
		return nil
	}
	var files []hitl.ShownFile
	for _, word := range append(slices.Clone(op.Argv[1:]), op.Inputs...) {
		names := []string{word}
		if _, value, ok := strings.Cut(word, "="); ok && strings.HasPrefix(word, "-") {
			names = append(names, value)
		}
		for _, name := range names {
			if name == "" {
				continue
			}
			abs, err := tools.ApprovalFilePath(tc, name)
			if err != nil {
				continue
			}
			if path := fspath.CanonicalPath(abs); path != "" {
				files = append(files, hitl.ShownFile{
					ActionFile: hitl.ActionFile{Named: name, Path: path, Change: hitl.FileNamed}, Revision: fspath.Revision(path),
				})
			}
		}
	}
	return files
}

type preparedPreInvokeCollection struct {
	reviews             []*hitl.PreparedApproval
	pendingEgress       []preRunEgressApproval
	toolPolicyReviews   []*hitl.PreparedApproval
	toolPolicyApprovals []preInvokeToolPolicyApproved
	secretPermission    *hitl.SecretPermission
}

// reviewPreInvokeApprovals runs every pre-run gate in preparation mode, refuses
// immediately if any gate refuses outright, and composes >= 1 approval items
// into a single card before execution proceeds.
func reviewPreInvokeApprovals(
	e *Executor,
	ctx context.Context,
	tool, profileID string,
	args, inspectArgs map[string]any,
	tc tools.ToolContext,
	request *capabilityrequest.CapabilityRequest,
	includeToolPolicy bool,
) (context.Context, error) {
	collected, err := collectPreInvokeApprovals(e, ctx, tool, profileID, args, inspectArgs, tc, request, includeToolPolicy)
	if err != nil || len(collected.reviews) == 0 {
		return ctx, err
	}
	confReq := e.Boundary.actionConfineRequest(ctx, tc)
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			NativeInputs: tc.Invocation.NativeInputs,
			Tool:         tool,
			Args:         inspectArgs,
			ToolCallID:   tc.Identity.ToolCallID,
			ActionID:     tc.EffectActionID(),
		},
		Presentation: hitl.ActionPresentation{
			Command: commandsurface.PrimaryCommandLine(inspectArgs, nil),
		},
		Scope: hitl.ActionScope{
			ProjectID:         tc.Identity.ProjectID,
			ProjectDir:        tc.ActiveRootPath(),
			SessionID:         tc.Identity.SessionID,
			RootSessionID:     tc.ChatSessionID(),
			GrantedWriteRoots: append([]string(nil), confReq.GrantedWriteRoots...),
		},
		Execution: hitl.ActionExecution{
			Contained: hitl.ContainedForRequest(confReq),
		},
		Resources: hitl.ActionResources{
			HostResources:        append([]string(nil), tc.Host.HostResources...),
			HostResourceFamilies: append([]string(nil), tc.Host.HostResourceFamilies...),
		},
	}
	plan, decision, err := hitl.ComposeCapabilityApprovals(action, collected.reviews)
	if err != nil {
		if errors.Is(err, hitl.ErrNoCommonApprovalDuration) {
			return ctx, nil
		}
		reject := toolrejection.ApprovalPlanInvalid()
		if reject.Data == nil {
			reject.Data = map[string]any{}
		}
		reject.Data["reason"] = err.Error()
		return ctx, e.Approvals.rejectApprovalErr(ctx, tool, tc.Identity.Agent, inspectArgs, reject)
	}
	var named []hitl.ProgramRead
	for _, review := range collected.toolPolicyReviews {
		named = append(named, hitl.NamedReads(*review.Request.ProposedAction, review.Request.Decision)...)
	}
	raise := buildComposedApprovalRaise(action, plan, decision, collected, tc)
	final, err := e.Approvals.raiseAndWaitToolApproval(ctx, raise)
	if err != nil {
		return ctx, err
	}
	ctx = hitl.WithPreparedApprovalAnswer(ctx, collected.reviews, final)
	e.Capabilities.recordComposedSocketDecisions(ctx, tc, tool, collected.reviews, hitl.CheckpointAuthorizes(final))
	if !hitl.CheckpointAuthorizes(final) {
		if len(collected.reviews) > 0 && len(collected.reviews) == len(collected.toolPolicyReviews) {
			return ctx, toolPolicyDeclineErr(e, final)
		}
		denialCode, denialPath := capabilityReviewDenialCodeAndPath(plan)
		reject := reviewedAccessReject(denialCode, final)
		if denialPath != "" {
			if reject.Data == nil {
				reject.Data = map[string]any{}
			}
			reject.Data["path"] = denialPath
			reject.Data["tool"] = tool
		}
		return ctx, e.Approvals.rejectApprovalErr(ctx, tool, tc.Identity.Agent, inspectArgs, reject)
	}
	commitPreRunEgressApprovals(e, ctx, collected.pendingEgress)
	// A lasting answer installed a grant instead, which can be revoked while the
	// program runs.
	if len(final.Result.GrantIDs) == 0 {
		tc.Files.ProgramReads.Open(named)
	}
	if len(collected.toolPolicyApprovals) > 0 {
		approved := slices.Clone(collected.toolPolicyApprovals)
		for i := range approved {
			approved[i].final = final
		}
		ctx = tools.WithOwnRevisions(context.WithValue(ctx, preInvokeToolPolicyApprovedKey{}, approved))
	}
	if raise.SecretScreenHit && collected.secretPermission != nil {
		ctx = context.WithValue(ctx, capabilityReviewSecretKey{}, collected.secretPermission)
	}
	return ctx, nil
}

func buildComposedApprovalRaise(
	action hitl.ProposedAction,
	plan *hitl.ApprovalPlan,
	decision *gate.Decision,
	collected preparedPreInvokeCollection,
	tc tools.ToolContext,
) toolApprovalRaise {
	secretIncluded := slices.ContainsFunc(plan.Subject.Targets, func(target hitl.ApprovalTarget) bool { return target.Kind == api.ApprovalTargetKindSecret })
	if len(collected.reviews) == 1 {
		req := collected.reviews[0].Request
		singleAction := hitl.ComposedApprovalAction(action, collected.reviews)
		title := req.Title
		if title == "" {
			title = plan.Subject.Title
		}
		coalesceKey := req.CoalesceGrantKey
		if coalesceKey == "" {
			coalesceKey = hitl.CapabilityApprovalKey(singleAction, plan).String()
		}
		reviewKeys := req.ReviewKeys
		if len(reviewKeys) == 0 {
			reviewKeys = hitl.PreparedReviewKeys(collected.reviews)
		}
		return toolApprovalRaise{
			Action:                 singleAction,
			Plan:                   plan,
			Decision:               decision,
			Title:                  title,
			ToolCallID:             tc.Identity.ToolCallID,
			ProjectID:              tc.Identity.ProjectID,
			ApprovalMatches:        req.ApprovalMatches,
			Explanation:            req.Explanation,
			Detection:              req.Detection,
			DetectionEndpoints:     req.DetectionEndpoints,
			GrantOffers:            req.GrantOffers,
			GrantDelta:             req.GrantDelta,
			SkipGrantOfferAutofill: true,
			ConsequenceBand:        req.ConsequenceBand,
			ConsequenceCode:        req.ConsequenceCode,
			ReviewKeys:             reviewKeys,
			CoalesceKey:            coalesceKey,
			Payload:                req.Payload,
			AIRationalePending:     req.AIRationalePending,
			SecretScreenHit:        secretIncluded || hitl.PayloadAs[*hitl.SecretScreen](req.Payload) != nil,
			Presence:               tc.Effects.Presence,
		}
	}
	return toolApprovalRaise{
		Action:                 action,
		Plan:                   plan,
		Decision:               decision,
		Title:                  plan.Subject.Title,
		ToolCallID:             tc.Identity.ToolCallID,
		ProjectID:              tc.Identity.ProjectID,
		SkipGrantOfferAutofill: true,
		ApprovalMatches:        plan.Presentation.ApprovalRules,
		Detection:              plan.Presentation.Detection,
		ConsequenceBand:        api.ConsequenceBand(plan.Presentation.ConsequenceBand),
		ConsequenceCode:        api.ConsequenceCode(plan.Presentation.ConsequenceCode),
		ReviewKeys:             hitl.PreparedReviewKeys(collected.reviews),
		CoalesceKey:            hitl.CapabilityApprovalKey(action, plan).String(),
		SecretScreenHit:        secretIncluded,
		Presence:               tc.Effects.Presence,
	}
}

func toolPolicyDeclineErr(e *Executor, final *hitl.CheckpointResponse) error {
	if final == nil {
		return e.Approvals.approvalRefusal(policycode.ApprovalDenied)
	}
	switch final.Status {
	case api.CheckpointStatusRejected, api.CheckpointStatusApproved:
		return e.Approvals.approvalRefusal(policycode.ApprovalDenied)
	case api.CheckpointStatusExpired:
		return e.Approvals.approvalRefusal(policycode.ApprovalExpired)
	case api.CheckpointStatusCanceled:
		return e.Approvals.approvalRefusal(policycode.ApprovalCanceled)
	default:
		return fmt.Errorf("approval decision unresolved: %s", final.Status)
	}
}

func collectPreInvokeApprovals(
	e *Executor,
	ctx context.Context,
	tool, profileID string,
	args, inspectArgs map[string]any,
	tc tools.ToolContext,
	request *capabilityrequest.CapabilityRequest,
	includeToolPolicy bool,
) (preparedPreInvokeCollection, error) {
	var out preparedPreInvokeCollection
	prepCtx := hitl.WithApprovalPreparation(ctx)
	prepTC := tc

	permission, err := e.Secrets.prepareSecretPermission(ctx, tool, inspectArgs, prepTC)
	if err != nil {
		return out, err
	}
	out.secretPermission = permission

	collect := func(err error) (*hitl.PreparedApproval, error) {
		if err == nil {
			return nil, nil
		}
		var review *hitl.PreparedApproval
		if errors.As(err, &review) {
			out.reviews = append(out.reviews, review)
			return review, nil
		}
		return nil, err
	}

	// 1. File access: write roots, read paths, native control-plane reads.
	prepCtx, err = e.Boundary.collectFileAccessReviews(prepCtx, tool, inspectArgs, &prepTC, request, collect)
	if err != nil {
		return out, err
	}

	// 2. Socket capability.
	socketPrepared := false
	sockets, err := e.Capabilities.preflightSocketCapability(prepCtx, tool, args, prepTC)
	if review, cErr := collect(err); cErr != nil {
		return out, cErr
	} else if review != nil {
		socketPrepared = true
	}
	if sockets != nil {
		prepTC.Socket.SocketGrants = append([]confine.SocketGrant(nil), sockets.SocketGrants...)
		prepTC.Socket.DurableSocketGrants = append([]confine.SocketGrant(nil), sockets.DurableSocketGrants...)
		prepTC.Socket.AuthorizedSocketDigests = append([]string(nil), sockets.AuthorizedSocketDigests...)
		prepTC.Socket.SocketActionDigest = sockets.ActionDigest
		prepTC.Socket.SocketScopes = maps.Clone(sockets.SocketScopes)
	}

	// 3. Direct IP capability.
	directPrepared := false
	var direct *directIPCapabilityPreflightResult
	if !reviewsCoverDirectIP(out.reviews) {
		direct, err = e.Capabilities.preflightDirectIPCapability(prepCtx, tool, args, prepTC, sockets != nil && sockets.ApprovalSatisfied)
		if review, cErr := collect(err); cErr != nil {
			return out, cErr
		} else if review != nil {
			directPrepared = true
		}
	} else {
		directPrepared = true
	}
	if direct != nil {
		prepTC.Direct.DirectIPRequested = direct.Requested
		prepTC.Direct.DirectIPDeclared = append([]string(nil), direct.Declared...)
		prepTC.Direct.DirectIPAuthorized = direct.Authorized
	} else if request != nil && request.DirectIP != nil {
		prepTC.Direct.DirectIPRequested = true
		prepTC.Direct.DirectIPDeclared = append([]string(nil), request.DirectIP.DeclaredDestinations...)
	}

	// 4. Local network capability.
	e.Boundary.applySessionListenGrant(prepCtx, &prepTC)
	e.Boundary.applySessionLoopbackGrant(prepCtx, &prepTC)
	if e.Capabilities.localNetworkGate == nil {
		if _, err := collect(func() error {
			_, e := e.Capabilities.preflightLocalListenCapability(prepCtx, tool, args, prepTC)
			return e
		}()); err != nil {
			return out, err
		}
		if _, err := collect(func() error {
			_, e := e.Capabilities.preflightLoopbackConnectCapability(prepCtx, tool, args, prepTC)
			return e
		}()); err != nil {
			return out, err
		}
	} else {
		_, _, err = e.Capabilities.preflightLocalNetworkCapability(prepCtx, tool, args, prepTC)
		if _, cErr := collect(err); cErr != nil {
			return out, cErr
		}
	}

	// 5. Execution capability (host_execution, process_control, credential_store).
	if request != nil {
		predictExecutionReviewCapabilities(&prepTC, request)
	}
	executionPrepared := false
	for _, execErr := range e.Process.reviewExecutionCapabilities(prepCtx, tool, inspectArgs, &prepTC) {
		if review, cErr := collect(execErr); cErr != nil {
			return out, cErr
		} else if review != nil {
			executionPrepared = true
		}
	}

	// 6. Known-host egress preflight.
	egressReviews, pendingEgress, err := preparePreRunEgress(e, prepCtx, tool, inspectArgs, prepTC)
	if err != nil {
		return out, err
	}
	out.reviews = append(out.reviews, egressReviews...)
	out.pendingEgress = append(out.pendingEgress, pendingEgress...)

	// 7. Tool policy preflight over the resolved native operations.
	if includeToolPolicy {
		authority := preparedCapabilityAuthority{
			sockets: sockets, direct: direct,
			socketPrepared: socketPrepared, directPrepared: directPrepared, executionPrepared: executionPrepared,
		}
		if err := collectToolPolicyReviews(e, ctx, prepCtx, tool, profileID, inspectArgs, tc, prepTC, authority, &out, collect); err != nil {
			return out, err
		}
	}
	return out, nil
}

// preparedCapabilityAuthority is what the capability preflights prepared for
// one call, which the tool policy preflight evaluates against.
type preparedCapabilityAuthority struct {
	sockets                                           *socketCapabilityPreflightResult
	direct                                            *directIPCapabilityPreflightResult
	socketPrepared, directPrepared, executionPrepared bool
}

// collectToolPolicyReviews resolves every native operation from the command
// plan using the same traversal, ResolveCommand lookup, and CatalogBinder
// argument binding that ProgramDispatcher uses, so any deny refuses outright
// with zero cards and any ask joins the one composed card with exact parity
// to the in-run check.
func collectToolPolicyReviews(
	e *Executor,
	ctx, prepCtx context.Context,
	tool, profileID string,
	inspectArgs map[string]any,
	tc, prepTC tools.ToolContext,
	authority preparedCapabilityAuthority,
	out *preparedPreInvokeCollection,
	collect func(error) (*hitl.PreparedApproval, error),
) error {
	sockets, direct := authority.sockets, authority.direct
	socketPrepared, directPrepared, executionPrepared := authority.socketPrepared, authority.directPrepared, authority.executionPrepared
	var resolvedOps []commandprogram.ResolvedNativeOperation
	var compoundInputs []string
	line := commandsurface.PrimaryCommandLine(inspectArgs, nil)
	if tc.Invocation.Contract.Owner == "processes" && line != "" && tc.Invocation.NativeOperation == nil && e.Approvals.approvalGate != nil {
		res, resolveErr := commandprogram.ResolveNativeOperations(ctx, line)
		if resolveErr != nil {
			return resolveErr
		}
		resolvedOps = res.Operations
		compoundInputs = commandsurface.CompoundStaticInputFiles(ctx, line)
	}
	if len(out.reviews) > 0 || len(resolvedOps) > 0 || len(compoundInputs) > 0 {
		if directPrepared {
			prepTC.Direct.DirectIPAuthorized = true
		}
		prepConfReq := e.Boundary.actionConfineRequest(prepCtx, prepTC)
		prepTC.Files.GrantedWriteRoots = append([]string(nil), prepConfReq.GrantedWriteRoots...)
		if sockets != nil && sockets.ReviewedApproval != nil {
			prepTC.Files.ApprovedFileAccess = append(prepTC.Files.ApprovedFileAccess, sockets.ReviewedApproval.FileAccess...)
			prepTC.RecordCurrentActionReview(inspectArgs, prepConfReq, sockets.ReviewedAction, sockets.ReviewedApproval)
		}
		if direct != nil && direct.ReviewedApproval != nil {
			prepTC.Files.ApprovedFileAccess = append(prepTC.Files.ApprovedFileAccess, direct.ReviewedApproval.FileAccess...)
			prepTC.RecordCurrentActionReview(inspectArgs, prepConfReq, direct.ReviewedAction, direct.ReviewedApproval)
		}
		prepBoundaryApproved := (sockets != nil && sockets.ApprovalSatisfied) ||
			socketPrepared ||
			(direct != nil && direct.ApprovalSatisfied) ||
			directPrepared ||
			prepTC.Direct.DirectIPAuthorized ||
			len(prepTC.Socket.AuthorizedSocketDigests) > 0 ||
			prepTC.HasExecutionApproval() ||
			executionPrepared

		// stage is the reached command a stage evaluation decides; the entry's
		// own evaluation has none.
		evalPolicy := func(evalTool string, stage toolcontract.CommandSpecification, evalArgs map[string]any, named []hitl.ShownFile, nodes ...string) error {
			evalTC := prepTC
			reached := stage.Name != ""
			unbound := false
			if reached || evalTool != tool {
				// A reached stage or compound redirect carries the entry that
				// reached it, without the entry's execution facts.
				evalTC.Invocation.PathArguments = e.Metadata.registry.ApprovalPathArguments(evalTool, nil)
				if evalTool == toolcontract.ToolRead && len(evalTC.Invocation.PathArguments) == 0 {
					evalTC.Invocation.PathArguments = []string{"path"}
				}
				evalTC.Invocation.EntryTool = tool
				evalTC.Execution = tools.InvocationExecution{}
			}
			if reached {
				boundOp := e.bindPreflightStageOperation(evalTool, stage, evalTC)
				unbound = boundOp == nil
				if def, ok := e.definitionFor(evalTool); ok {
					evalTC.Invocation.Contract = def.Contract
				} else if contract, ok := toolcontract.Lookup(evalTool); ok {
					evalTC.Invocation.Contract = contract
				} else if boundOp != nil {
					evalTC.Invocation.Contract = boundOp.Definition().Facts().Contract
				}
				if boundOp != nil {
					evalTC.Invocation.NativeOperation = boundOp
				}
			} else if evalTool != tool {
				if def, ok := e.definitionFor(evalTool); ok {
					evalTC.Invocation.Contract = def.Contract
				} else if contract, ok := toolcontract.Lookup(evalTool); ok {
					evalTC.Invocation.Contract = contract
				}
			}
			evalConfReq := e.Boundary.actionConfineRequest(prepCtx, evalTC)
			if unbound {
				// An operation that binds only to what the stage reaches, such
				// as an umbrella command's subcommand, is decided when reached.
				// Deny rules depend on identity alone and still refuse now.
				return e.stageDenyRule(prepCtx, evalTool, profileID, evalArgs, evalTC, evalConfReq)
			}
			var capturedApproval *hitl.ApprovalResult
			captureCtx := context.WithValue(prepCtx, preInvokeToolPolicyCaptureKey{}, &capturedApproval)
			_, policyErr := e.applyPreInvokePolicy(captureCtx, evalTool, profileID, evalArgs, &evalTC, evalConfReq, prepBoundaryApproved)
			// A stage bound to a native operation is bound here with
			// placeholder scope and the form's first effect, so its operation
			// refusal may differ from the run's and is left to the stage.
			// Deny rules depend on identity alone and still refuse now; they
			// follow the profile, so they are asked apart.
			if reached && policyErr != nil && evalTC.Invocation.NativeOperation != nil {
				var reject *toolrejection.ToolReject
				if errors.As(policyErr, &reject) && reject.Code != policycode.ApprovalRuleDenied {
					return e.stageDenyRule(prepCtx, evalTool, profileID, evalArgs, evalTC, evalConfReq)
				}
			}
			review, cErr := collect(policyErr)
			if cErr != nil {
				return cErr
			}
			if review != nil {
				out.toolPolicyReviews = append(out.toolPolicyReviews, review)
				if capturedApproval != nil {
					capturedApproval.Shown.Files = append(capturedApproval.Shown.Files, named...)
					out.toolPolicyApprovals = append(out.toolPolicyApprovals, preInvokeToolPolicyApproved{tool: evalTool, nodes: nodes, approval: capturedApproval})
				}
			}
			return nil
		}

		sameForm := func(op commandprogram.ResolvedNativeOperation) string {
			return e.Metadata.registry.ProgramStageTool(op.Tool, op.Command) + "\x00" + strconv.FormatBool(op.Dynamic) + "\x00" + strings.Join(op.Argv, "\x00") + "\x00<\x00" + strings.Join(op.Inputs, "\x00")
		}
		nodes := map[string][]string{}
		for _, op := range resolvedOps {
			nodes[sameForm(op)] = append(nodes[sameForm(op)], op.Node)
		}
		evaluatedLowered := map[string]bool{}
		for _, op := range resolvedOps {
			// A reached stage runs as its own native operation: the catalog
			// stage tool when the registry offers it for the command, and
			// otherwise the command's own execution. The dispatcher resolves
			// the same identity, so the stage is decided here under it.
			stageTool := e.Metadata.registry.ProgramStageTool(op.Tool, op.Command)
			review := op.Review
			review.OperationID = stageTool
			opKey := sameForm(op)
			if evaluatedLowered[opKey] {
				continue
			}
			evaluatedLowered[opKey] = true
			if err := evalPolicy(stageTool, op.Spec, review.Arguments(), namedFiles(op, prepTC), nodes[opKey]...); err != nil {
				return err
			}
		}
		for _, input := range compoundInputs {
			if err := evalPolicy(toolcontract.ToolRead, toolcontract.CommandSpecification{}, map[string]any{"path": input}, nil); err != nil {
				return err
			}
		}
		if len(out.reviews) > 0 {
			if err := evalPolicy(tool, toolcontract.CommandSpecification{}, inspectArgs, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// collectFileAccessReviews prepares the write-root, read-path and control-plane
// read reviews. Reviewed write roots are recorded on the returned context so
// later capabilities see the roots the card will grant.
func (b *Boundary) collectFileAccessReviews(
	ctx context.Context,
	tool string,
	inspectArgs map[string]any,
	tc *tools.ToolContext,
	request *capabilityrequest.CapabilityRequest,
	collect func(error) (*hitl.PreparedApproval, error),
) (context.Context, error) {
	if request != nil && tc.Invocation.Contract.Supports(toolcontract.CapabilityWriteRoot) {
		reviewed := false
		for _, root := range request.WriteRoots {
			_, err := b.preflightWriteRootTarget(ctx, tool, inspectArgs, tc, root)
			review, err := collect(err)
			if err != nil {
				return ctx, err
			}
			reviewed = reviewed || review != nil
		}
		if reviewed {
			canonRoots := make([]string, 0, len(request.WriteRoots))
			for _, root := range request.WriteRoots {
				if c := pathgrant.Canonical(root); c != "" {
					root = c
				}
				canonRoots = append(canonRoots, root)
			}
			ctx = context.WithValue(ctx, capabilityReviewRootsKey{}, canonRoots)
		}
	}
	if request != nil && tc.Invocation.Contract.Supports(toolcontract.CapabilityReadPath) {
		for _, path := range request.ReadPaths {
			if _, err := collect(b.authorizeReadPath(ctx, tool, inspectArgs, tc, path)); err != nil {
				return ctx, err
			}
		}
	}
	review, err := collect(b.preflightNativeControlPlaneReads(ctx, tool, inspectArgs, tc))
	if err != nil {
		return ctx, err
	}
	ctx = withPreparedNativeControlPlaneReads(ctx, review)
	if b.sessionReadOverlay != nil {
		tc.Files.SessionReadPaths = append([]string(nil), b.sessionReadOverlay(ctx, tc.Identity.SessionID, tc.Identity.ParentSessionID)...)
	}
	if request != nil && len(request.ReadPaths) > 0 {
		tc.Files.SessionReadPaths = append(tc.Files.SessionReadPaths, request.ReadPaths...)
	}
	return ctx, nil
}

// bindPreflightStageOperation binds the definition the dispatcher binds for a
// reached stage: the registry's operation for evalTool when it is offered for
// the command, and otherwise the command's own catalog execution.
func (e *Executor) bindPreflightStageOperation(evalTool string, command toolcontract.CommandSpecification, evalTC tools.ToolContext) *toolcontract.BoundOperation {
	opCommand := command.Name
	if evalTool == "" || opCommand == "" || evalTC.Identity.SessionID == "" || evalTC.EffectActionID() == "" {
		return nil
	}
	var def toolcontract.OperationDefinition
	if _, offered := e.Metadata.registry.ProgramStageOperation(evalTool, opCommand); offered {
		contract, ok := toolcontract.Lookup(evalTool)
		if !ok {
			return nil
		}
		offeredDef, err := toolcontract.ToolOperation(evalTool, json.RawMessage(`{"type":"object"}`), contract)
		if err != nil {
			return nil
		}
		def = offeredDef
	} else if evalTool == opCommand {
		catalog, err := toolcontract.ReadOnlyLanguageV1()
		if err != nil {
			return nil
		}
		catalogDef, err := toolcontract.CatalogCommandOperation(command, catalog.Language.Limits)
		if err != nil {
			return nil
		}
		def = catalogDef
	} else {
		return nil
	}
	readOnly := evalTC.Source.ReadOnly || evalTC.Source.AskMode
	mode := ""
	for _, form := range def.Facts().Commands {
		if form.Name == opCommand && len(form.Effects) > 0 {
			if selected, ok := form.SelectMode(toolcontract.ModeFacts{ReadOnlyAuthority: readOnly}); ok {
				mode = selected
			} else {
				mode = form.Effects[0].Mode
			}
			break
		}
	}
	if mode == "" {
		return nil
	}
	scope := toolcontract.OperationScope{Kind: toolcontract.SessionOperationScope}
	if evalTC.Identity.ProjectID != "" {
		scope = toolcontract.OperationScope{Kind: toolcontract.ProjectOperationScope, ProjectID: evalTC.Identity.ProjectID}
	}
	actorID := evalTC.Identity.Agent
	if actorID == "" {
		actorID = "preflight"
	}
	inv := toolcontract.OperationInvocation{
		Kind:          toolcontract.ProgramChildInvocation,
		Identity:      toolcontract.ExecutionIdentity{ProgramID: "preflight", NodeID: "preflight", ExecutionID: evalTC.EffectActionID()},
		ActorID:       actorID,
		SessionID:     evalTC.Identity.SessionID,
		Scope:         scope,
		SourceUnitID:  "preflight",
		Span:          toolcontract.SourceSpan{Line: 1, Column: 1},
		CatalogDigest: toolcontract.LanguageCatalogDigest(),
	}
	bound, err := toolcontract.BindOperation(def, inv, opCommand, mode, nil)
	if err != nil {
		return nil
	}
	return &bound
}

// capabilityReviewDenialCodeAndPath is the refusal a declined capability card
// reports for its first target kind that has one; a path-backed refusal also
// names the target's label. The switch names every approval target kind.
func capabilityReviewDenialCodeAndPath(plan *hitl.ApprovalPlan) (policycode.Code, string) {
	if plan == nil {
		return policycode.SandboxApprovalUnavailable, ""
	}
	for _, target := range plan.Subject.Targets {
		switch target.Kind {
		case api.ApprovalTargetKindWriteRoot, api.ApprovalTargetKindCredentialFile, api.ApprovalTargetKindKeyMaterial:
			return policycode.SandboxWriteRootDenied, strings.TrimSpace(target.Label)
		case api.ApprovalTargetKindReadPath:
			return policycode.SandboxReadPathDenied, strings.TrimSpace(target.Label)
		case api.ApprovalTargetKindPath:
			if access, _ := target.Details["access"].(string); access == string(pathgrant.AccessRead) {
				return policycode.SandboxReadPathDenied, strings.TrimSpace(target.Label)
			}
			return policycode.SandboxWriteRootDenied, strings.TrimSpace(target.Label)
		case api.ApprovalTargetKindSocket:
			return policycode.SandboxSocketPathDenied, strings.TrimSpace(target.Label)
		case api.ApprovalTargetKindProcessControl, api.ApprovalTargetKindCredentialStore, api.ApprovalTargetKindHostExecution:
			return policycode.SandboxExecutionCapabilityDenied, ""
		case api.ApprovalTargetKindDirectIP:
			return policycode.SandboxDirectIpDenied, ""
		case api.ApprovalTargetKindLocalPort:
			return localPortDenialCode(target), ""
		case api.ApprovalTargetKindLocalListen, api.ApprovalTargetKindLoopbackConnect:
			return policycode.SandboxLocalNetworkDenied, ""
		case api.ApprovalTargetKindAction, api.ApprovalTargetKindActionSet, api.ApprovalTargetKindTool,
			api.ApprovalTargetKindHostResource, api.ApprovalTargetKindPackage, api.ApprovalTargetKindDestination,
			api.ApprovalTargetKindSecret, api.ApprovalTargetKindSecretRecipient,
			api.ApprovalTargetKindProcessInventory, api.ApprovalTargetKindProcess,
			api.ApprovalTargetKindControlPlaneRead, api.ApprovalTargetKindControlPlaneWrite:
		}
	}
	return policycode.SandboxApprovalUnavailable, ""
}

// localPortDenialCode is the refusal the single-axis and combined local
// network reviews give for the directions a local port target asks for.
func localPortDenialCode(target hitl.ApprovalTarget) policycode.Code {
	listen, _ := target.Details["listen"].(bool)
	connect, _ := target.Details["connect"].(bool)
	switch {
	case listen && connect:
		return policycode.SandboxLocalNetworkDenied
	case listen:
		return policycode.SandboxLocalListenDenied
	default:
		return policycode.SandboxLoopbackConnectDenied
	}
}

func reviewsCoverDirectIP(reviews []*hitl.PreparedApproval) bool {
	for _, review := range reviews {
		for _, target := range review.Request.ApprovalPlan.Subject.Targets {
			if target.Kind == api.ApprovalTargetKindDirectIP {
				return true
			}
		}
	}
	return false
}

// These facts exist only while preparing a combined card, never as launch authority.
func predictExecutionReviewCapabilities(tc *tools.ToolContext, request *capabilityrequest.CapabilityRequest) {
	if request.LocalListen != nil {
		tc.Local.LocalListenGranted = true
		if len(request.LocalListen.Ports) > 0 {
			tc.Local.LocalListenPorts = request.LocalListen.Ports
		}
		if request.DirectIP != nil {
			tc.Local.LocalListenPorts = nil
		}
	}
	if request.LoopbackConnect != nil {
		tc.Local.LoopbackConnectGranted = true
		if len(request.LoopbackConnect.Ports) > 0 {
			tc.Local.LoopbackConnectPorts = request.LoopbackConnect.Ports
		}
		if request.DirectIP != nil {
			tc.Local.LoopbackConnectPorts = nil
		}
	}
	if len(request.SocketPaths) > 0 && len(tc.Socket.SocketGrants) == 0 {
		grants, reject := capabilityrequest.ResolveCapabilitySockets(request)
		if reject == nil {
			tc.Socket.SocketGrants = grants
		}
	}
}
