package toolexecution

import (
	"context"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// ApprovalPolicyEngine evaluates sandbox profiles then user approval rules.
type ApprovalPolicyEngine struct {
	profile *toolprofiles.ProfilePolicyEngine
	gate    hitl.ApprovalGate
}

// NewApprovalPolicyEngine constructs a policy engine with profile and approval checks.
func NewApprovalPolicyEngine(profile *toolprofiles.ProfilePolicyEngine, gate hitl.ApprovalGate) *ApprovalPolicyEngine {
	return &ApprovalPolicyEngine{profile: profile, gate: gate}
}

func (p *ApprovalPolicyEngine) WaitConditions(profileID string) []string {
	if p == nil || p.profile == nil {
		return nil
	}
	return p.profile.WaitConditions(profileID)
}

func (p *ApprovalPolicyEngine) WatchConditions(profileID string) []string {
	if p == nil || p.profile == nil {
		return nil
	}
	return p.profile.WatchConditions(profileID)
}

// CommandEffects delegates to the underlying profile policy engine.
func (p *ApprovalPolicyEngine) CommandEffects(ctx context.Context, profileID string) (toolcontract.CommandEffects, error) {
	if p == nil || p.profile == nil {
		return 0, nil
	}
	return p.profile.CommandEffects(ctx, profileID)
}

// EvaluateForList returns tools allowed by the sandbox profile only (not approval ask/deny).
func (p *ApprovalPolicyEngine) EvaluateForList(ctx context.Context, eval platform.PolicyContext) (*platform.PolicyDecision, error) {
	if p == nil || p.profile == nil {
		return &platform.PolicyDecision{Allowed: true}, nil
	}
	return p.profile.Evaluate(ctx, eval)
}

// Evaluate checks profile access then approval rules.
func (p *ApprovalPolicyEngine) Evaluate(ctx context.Context, eval platform.PolicyContext) (*platform.PolicyDecision, error) {
	decision, err := p.profile.Evaluate(ctx, eval)
	if err != nil {
		return nil, err
	}
	if decision.Blocked {
		return decision, nil
	}
	if p.gate == nil {
		return decision, nil
	}

	action := proposedActionFromPolicy(eval)
	approval, err := p.gate.Evaluate(ctx, action)
	if err != nil {
		return nil, err
	}
	if approval.Denied {
		return ruleDenyDecision(eval, approval)
	}
	if approval.Required() && !hitl.CurrentActionReviewCovers(action, approval.Decision, approval.DetectionCitation, approval.MatchedRules) {
		return &platform.PolicyDecision{
			Allowed:            false,
			RequiresApproval:   true,
			ApprovalActionType: eval.ToolName,
			Approval:           approval,
		}, nil
	}
	return &platform.PolicyDecision{Allowed: true}, nil
}

// ruleDenyDecision is the policy decision for an action a deny rule refuses.
func ruleDenyDecision(eval platform.PolicyContext, approval *hitl.ApprovalResult) (*platform.PolicyDecision, error) {
	if approval == nil || approval.DenyCode.IsZero() {
		return nil, &toolprofiles.InvalidPolicyDecisionError{Tool: eval.ToolName, ProfileID: eval.ProfileID}
	}
	return &platform.PolicyDecision{
		Blocked:     true,
		RejectCode:  approval.DenyCode,
		RejectData:  denyRejectData(eval, approval),
		BlockReason: approval.DenyCode.String(),
		Approval:    approval,
	}, nil

}

// stageDenyRule refuses a program stage that a deny rule names, before the
// run, even when the stage's profile would refuse it once reached.
func (e *Executor) stageDenyRule(ctx context.Context, tool, profileID string, args map[string]any, tc tools.ToolContext, confReq confine.Request) error {
	if e.Approvals.approvalGate == nil {
		return nil
	}
	eval := e.Boundary.preInvokePolicyContext(tool, profileID, args, tc, confReq)
	// A deny on the entry that reaches the stage refuses it too, whether or
	// not the stage binds a native operation.
	eval.EntryTool = tc.Invocation.EntryTool
	approval, err := e.Approvals.approvalGate.Evaluate(ctx, proposedActionFromPolicy(eval))
	if err != nil || !approval.Denied {
		return err
	}
	decision, err := ruleDenyDecision(eval, approval)
	if err != nil {
		return err
	}
	return e.Approvals.rejectBlockedDecision(ctx, eval, decision, approval)
}

func executionBoundaryDigestForPolicy(confReq confine.Request) string {
	if !confReq.HostExecution && !confReq.ProcessControl && !confReq.CredentialStore {
		return ""
	}
	return tools.ExecutionBoundaryDigest(confReq)
}

func normalizedPolicyConfineRequestFromParts(
	confReq confine.Request,
	projectDir string,
	directIPRequested, authorizedDirectIP bool,
) confine.Request {
	if !confReq.ReadOnlyProject && len(confReq.Roots) == 0 && strings.TrimSpace(projectDir) != "" {
		confReq.Roots = []string{projectDir}
	}
	if (directIPRequested || authorizedDirectIP) && confReq.Egress != confine.EgressDirectIP {
		confReq.Egress = confine.EgressDirectIP
		confReq.SocksProxyEnv = false
	}
	return confReq
}

// Path rules include scalar, list, and batch endpoints, and every file a
// command plan streams to or from.
func filesFromArgs(tool string, args map[string]any, declared []string, native *toolcontract.BoundOperation) []string {
	if args == nil {
		return nil
	}
	// Bound targets come first and in order: the gate pairs files with targets
	// by position.
	targets := nativePathTargetsFromArgs(tool, args, native)
	files := make([]string, 0, len(targets))
	for _, target := range targets {
		files = append(files, target.Path)
	}
	if ownerPathTargets(tool, args, native) != nil {
		return files
	}
	var named []string
	switch {
	case toolcontract.IsClass(tool, toolcontract.ClassCommandSurface):
		named = commandStreamFiles(args)
	case toolcontract.IsClass(tool, toolcontract.ClassStaticPageTarget):
		named = staticPageFiles(args)
	default:
		named = toolschema.PathArgumentValues(declared, args)
	}
	if len(files) == 0 {
		return named
	}
	for _, path := range named {
		if !slices.Contains(files, path) {
			files = append(files, path)
		}
	}
	return files
}

// saveAsApprovalTarget extracts and normalizes an optional save_as destination
// for pre-invoke approval, grant matching, and audit recording using the shared
// scratchexport destination contract. Invalid destinations never gain an
// accepted target identity.
func saveAsApprovalTarget(tool string, args map[string]any) (string, bool) {
	if args == nil {
		return "", false
	}
	raw, ok := args[scratchexport.SaveAsArgName].(string)
	if !ok || raw == "" {
		return "", false
	}
	effect, err := scratch.BuildDestinationEffect(tool, raw)
	if err != nil || effect.NormalizedPath == "" {
		return "", false
	}
	return effect.NormalizedPath, true
}

// nativePathTargetsFromArgs consumes the owner-bound projection. It never
// guesses file operands from an argv word or a command's help prose.
//
// A save_as destination is a write target of any call that carries one, with
// or without an owner-bound projection.
func nativePathTargetsFromArgs(tool string, args map[string]any, native *toolcontract.BoundOperation) []hitl.NativePathTarget {
	targets := ownerPathTargets(tool, args, native)
	if dest, ok := saveAsApprovalTarget(tool, args); ok {
		targets = append(targets, hitl.NativePathTarget{Path: dest, Write: true})
	}
	return targets
}

func ownerPathTargets(tool string, args map[string]any, native *toolcontract.BoundOperation) []hitl.NativePathTarget {
	if tool == toolcontract.ToolCapturePage {
		return capturePathTargets(args)
	}
	if !ownerBoundPaths(tool, native) {
		return nil
	}
	paths, present := toolcontract.CommandPathsFrom(args)
	if !present {
		return nil
	}
	targets := []hitl.NativePathTarget{}
	for _, path := range paths.Reads {
		if path != "" {
			targets = append(targets, hitl.NativePathTarget{Path: path})
		}
	}
	for _, path := range paths.Writes {
		if path != "" {
			targets = append(targets, hitl.NativePathTarget{Path: path, Write: true})
		}
	}
	return targets
}

// ownerBoundPaths reports whether a native owner wrote the path projection in
// args: the command surface, a command-only operation, or the operation the
// host bound for this call. Any other caller's arguments never name targets.
func ownerBoundPaths(tool string, native *toolcontract.BoundOperation) bool {
	if toolcontract.IsClass(tool, toolcontract.ClassCommandSurface) || toolcontract.IsCommandOperation(tool) {
		return true
	}
	return native != nil && native.Definition().ReadOnlyFacts().Identity == tool
}

// commandStreamFiles reads redirection and stream-field paths from the plan.
// A plan that does not parse cannot run; its explicit fields still name files.
func commandStreamFiles(args map[string]any) []string {
	plan, err := commandsurface.ParsePlan(args)
	if err == nil {
		return append(plan.WritePaths(), plan.ReadPaths()...)
	}
	var files []string
	for _, key := range []string{"stdout_to", "stderr_to", "stdin_from"} {
		if s, ok := args[key].(string); ok && strings.TrimSpace(s) != "" {
			files = append(files, strings.TrimSpace(s))
		}
	}
	return files
}

// proposedActionFromPolicy builds the gate input, stamping Contained from the
// same confine request the executor's spawn path will apply.
func proposedActionFromPolicy(eval platform.PolicyContext) hitl.ProposedAction {
	confReq := normalizedPolicyConfineRequestFromParts(eval.ConfineRequest, eval.ProjectDir, eval.DirectIPRequested, eval.AuthorizedDirectIP)
	return hitl.ProposedAction{
		Mutations: hitl.ActionMutations{
			AgentPolicy: policyWriteTargets(confReq, eval.ProjectDir),
		},
		Invocation: hitl.ActionInvocation{
			NativeInputs:        eval.NativeInputs,
			Tool:                eval.ToolName,
			EntryTool:           eval.EntryTool,
			CatalogOperation:    hitl.CatalogOperationFor(eval.NativeOperation),
			BoundStages:         toolcontract.CloneExecutionStages(eval.BoundStages),
			Args:                eval.ToolArgs,
			Files:               append(filesFromArgs(eval.ToolName, eval.ToolArgs, eval.PathArguments, eval.NativeOperation), policyWritePaths(confReq)...),
			ResolvedFiles:       append(append([]string(nil), eval.ResolvedFiles...), policyWritePaths(confReq)...),
			NativePathTargets:   append([]hitl.NativePathTarget(nil), eval.NativePathTargets...),
			ApprovedFileAccess:  append([]pathgrant.Path(nil), eval.ApprovedFileAccess...),
			CurrentActionReview: eval.CurrentActionReview,
			ActionID:            eval.ActionID,
		},
		Resources: hitl.ActionResources{
			ApprovalCategory:     eval.ApprovalCategory,
			ApprovalSubject:      eval.ApprovalSubject,
			HostResources:        append([]string(nil), eval.HostResources...),
			HostResourceFamilies: append([]string(nil), eval.HostResourceFamilies...),
		},
		Scope: hitl.ActionScope{
			ProjectID:          eval.ProjectID,
			ProjectDir:         eval.ProjectDir,
			SessionID:          eval.SessionID,
			RootSessionID:      eval.ChatSessionID(),
			SessionScratchRoot: confReq.SessionScratchRoot,
			SessionOutputRoot:  confReq.SessionOutputRoot,
			GrantedWriteRoots:  append([]string(nil), confReq.GrantedWriteRoots...),
		},
		Execution: hitl.ActionExecution{
			WritesUnread:                    eval.WritesUnread,
			Contained:                       hitl.ContainedForRequest(confReq),
			ExecutionBoundaryDigest:         executionBoundaryDigestForPolicy(confReq),
			AuthorizedExecutionCapabilities: append([]string(nil), eval.AuthorizedExecutionCapabilities...),
			PackageExecution:                eval.PackageExecution,
		},
		Sockets: hitl.ActionSockets{
			SocketGrants:            append([]confine.SocketGrant(nil), eval.SocketGrants...),
			SocketScopes:            maps.Clone(eval.SocketScopes),
			AuthorizedSocketDigests: append([]string(nil), eval.AuthorizedSocketDigests...),
		},
		Egress: hitl.ActionEgress{
			AuthorizedDirectIP:   eval.AuthorizedDirectIP,
			DirectIPRequested:    eval.DirectIPRequested,
			Visibility:           directIPVisibility(eval.DirectIPRequested),
			DeclaredDestinations: append([]string(nil), eval.DeclaredDestinations...),
		},
	}
}

// denyRejectData is the denied path and first matched rule plus tool and profile.
func denyRejectData(eval platform.PolicyContext, approval *hitl.ApprovalResult) map[string]any {
	data := map[string]any{"tool": eval.ToolName, "profile": eval.ProfileID}
	if approval == nil {
		return data
	}
	if subject := strings.TrimSpace(approval.DenySubject); subject != "" {
		data["path"] = subject
	}
	if len(approval.MatchedRules) == 0 {
		return data
	}
	primary := approval.MatchedRules[0]
	data["rule_unit_id"] = primary.UnitID
	data["rule_pack_id"] = primary.PackID
	data["rule_scope"] = primary.Scope
	data["rule_category"] = primary.Category
	data["rule_pattern"] = primary.Pattern
	if primary.Command != "" {
		data["command"] = primary.Command
	}
	data["rule_match_count"] = strconv.Itoa(len(approval.MatchedRules))
	return data
}

// staticPageFiles names the mounted tree a static page reads; path selects a URL
// inside that tree, so a page without project_dir reads no file.
func staticPageFiles(args map[string]any) []string {
	dir, _ := args["project_dir"].(string)
	if dir = strings.TrimSpace(dir); dir == "" {
		return nil
	}
	entry, _ := args["path"].(string)
	rel := strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(entry)), "/")
	if rel == "" {
		rel = "index.html"
	}
	target := filepath.Join(dir, filepath.FromSlash(rel))
	files := []string{dir, target}
	// Static directory URLs fall back to index.html.
	if !strings.HasSuffix(rel, "index.html") {
		files = append(files, filepath.Join(target, "index.html"))
	}
	return files
}

// capturePathTargets reads the mounted page and writes only into the destination
// the contract declares, so a capture without one stays a read. Each saved file
// is reviewed again at its own path before it appears.
func capturePathTargets(args map[string]any) []hitl.NativePathTarget {
	targets := []hitl.NativePathTarget{}
	for _, file := range staticPageFiles(args) {
		targets = append(targets, hitl.NativePathTarget{Path: file})
	}
	contract, _ := toolcontract.Lookup("capture_page")
	if dir, writes := contract.FileDestination(args); writes {
		targets = append(targets, hitl.NativePathTarget{Path: dir, Write: true})
	}
	return targets
}
