package toolexecution

import (
	"context"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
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

// RecallRecordOnly delegates to the underlying profile policy engine.
func (p *ApprovalPolicyEngine) RecallRecordOnly(ctx context.Context, profileID string) bool {
	if p == nil || p.profile == nil {
		return false
	}
	return p.profile.RecallRecordOnly(ctx, profileID)
}

// RecallViewPolicy delegates to the underlying profile policy engine.
func (p *ApprovalPolicyEngine) RecallViewPolicy(ctx context.Context, profileID string) (grants, denies map[string]bool, recordOnly, recallDenied bool) {
	if p == nil || p.profile == nil {
		return nil, nil, false, false
	}
	return p.profile.RecallViewPolicy(ctx, profileID)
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
		return ruleDenyDecision(eval, approval), nil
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
func ruleDenyDecision(eval platform.PolicyContext, approval *hitl.ApprovalResult) *platform.PolicyDecision {
	return &platform.PolicyDecision{
		Blocked:     true,
		RejectCode:  approval.DenyCode,
		RejectData:  denyRejectData(eval, approval),
		BlockReason: approval.DenyCode,
		Approval:    approval,
	}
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
	decision := ruleDenyDecision(eval, approval)
	e.Approvals.recordToolDenied(ctx, eval, decision, approval)
	return e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, toolprofiles.PolicyBlockReject(decision, tool, profileID))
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

// pathArgKeys are the scalar/list argument names that name a file a tool will touch.
var pathArgKeys = []string{"path", "paths", "dest"}

// pairArgKeys identify batch file-operation arguments.
var pairArgKeys = []string{"copies", "moves"}

// pairPathKeys are the canonical endpoints inside a pair.
var pairPathKeys = []string{"from", "to"}

// commandStreamTools bind stream files through a command plan.
var commandStreamTools = map[string]bool{"command": true, "verify": true, "terminal_open": true}

// Path rules include scalar, list, and batch endpoints, and every file a
// command plan streams to or from.
func filesForAction(tool string, args map[string]any, targets []hitl.NativePathTarget, operation *toolcontract.BoundOperation, stages []toolcontract.ExecutionStage) []string {
	// An export on its own cannot replace the tool's ordinary operands.
	if targets != nil && (tool == "capture_page" || ownsPathTargets(operation, stages)) {
		return targetFiles(targets)
	}
	return filesFromArgs(tool, args)
}

func targetFiles(targets []hitl.NativePathTarget) []string {
	files := make([]string, 0, len(targets))
	for _, target := range targets {
		files = append(files, target.Path)
	}
	return files
}

func filesFromArgs(tool string, args map[string]any) []string {
	if args == nil {
		return nil
	}
	appendSaveAs := func(files []string) []string {
		if dest, ok := saveAsApprovalTarget(tool, args); ok {
			for _, f := range files {
				if f == dest {
					return files
				}
			}
			files = append(files, dest)
		}
		return files
	}
	if tool == "capture_page" {
		return targetFiles(capturePathTargets(args))
	}
	if commandStreamTools[tool] {
		return appendSaveAs(commandStreamFiles(args))
	}
	switch tool {
	case "page_open", "measure_page":
		return appendSaveAs(staticPageFiles(args))
	}
	var files []string
	appendString := func(v any) {
		if s, ok := v.(string); ok && s != "" {
			files = append(files, s)
		}
	}
	for _, key := range pathArgKeys {
		v, ok := args[key]
		if !ok {
			continue
		}
		switch t := v.(type) {
		case string:
			appendString(t)
		case []any:
			for _, item := range t {
				appendString(item)
			}
		case []string:
			files = append(files, t...)
		}
	}
	files = append(files, pairFilesFromArgs(args)...)
	return appendSaveAs(files)
}

// saveAsApprovalTarget extracts and normalizes an optional save_as destination
// for pre-invoke approval, grant matching, and audit recording.
func saveAsApprovalTarget(tool string, args map[string]any) (string, bool) {
	if _, ok := scratchexport.ToolSupportsSaveAs(tool); !ok || args == nil {
		return "", false
	}
	raw, ok := args[scratchexport.SaveAsArgName].(string)
	if !ok || strings.TrimSpace(raw) == "" {
		return "", false
	}
	effect, err := scratchexport.BuildDestinationEffect(tool, raw)
	if err == nil && effect.NormalizedPath != "" {
		return effect.NormalizedPath, true
	}
	return "", false
}

func ownsPathTargets(operation *toolcontract.BoundOperation, stages []toolcontract.ExecutionStage) bool {
	return operation != nil && len(stages) > 0
}

// Native owners bind path_targets after parsing argv. A caller-supplied
// argument by the same name cannot replace ordinary file declarations.
func nativePathTargets(tool string, args map[string]any, tc tools.ToolContext) []hitl.NativePathTarget {
	if tool == "capture_page" {
		return capturePathTargets(args)
	}
	var targets []hitl.NativePathTarget
	if ownsPathTargets(tc.Invocation.NativeOperation, tc.Invocation.NativeStages) {
		if groups, ok := args["path_targets"].(map[string]any); ok {
			targets = boundPathTargets(groups)
		}
		if targets == nil {
			return nil
		}
	}
	if dest, ok := saveAsApprovalTarget(tool, args); ok {
		targets = append(targets, hitl.NativePathTarget{Path: dest, Write: true})
	}
	return targets
}

func boundPathTargets(groups map[string]any) []hitl.NativePathTarget {
	// ArgvReview emits both arrays even when there are no file operands.
	// A hosted control-plane read emits only its nonempty exact reads.
	reads, ok := groups["read"].([]any)
	if !ok || reads == nil {
		return nil
	}
	writes, ok := groups["write"].([]any)
	if len(groups) != 1 || len(reads) == 0 {
		if len(groups) != 2 || !ok || writes == nil {
			return nil
		}
	}
	targets := make([]hitl.NativePathTarget, 0, len(reads)+len(writes))
	for i, items := range [][]any{reads, writes} {
		for _, item := range items {
			path, ok := item.(string)
			if !ok || path == "" {
				return nil
			}
			targets = append(targets, hitl.NativePathTarget{Path: path, Write: i == 1})
		}
	}
	return targets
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

// pairFilesFromArgs pulls both endpoints out of a batch-of-pairs argument.
func pairFilesFromArgs(args map[string]any) []string {
	var files []string
	for _, key := range pairArgKeys {
		items, ok := args[key].([]any)
		if !ok {
			continue
		}
		for _, item := range items {
			pair, ok := item.(map[string]any)
			if !ok {
				continue
			}
			for _, field := range pairPathKeys {
				if s, ok := pair[field].(string); ok && s != "" {
					files = append(files, s)
				}
			}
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
			BoundStages:         toolcontract.CloneExecutionStages(eval.BoundStages),
			Args:                eval.ToolArgs,
			Files:               append(filesForAction(eval.ToolName, eval.ToolArgs, eval.NativePathTargets, eval.NativeOperation, eval.BoundStages), policyWritePaths(confReq)...),
			ResolvedFiles:       append(append([]string(nil), eval.ResolvedFiles...), policyWritePaths(confReq)...),
			NativePathTargets:   slices.Clone(eval.NativePathTargets),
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
			Contained:                       hitl.ContainedForRequest(confReq),
			ExecutionBoundaryDigest:         executionBoundaryDigestForPolicy(confReq),
			AuthorizedExecutionCapabilities: append([]string(nil), eval.AuthorizedExecutionCapabilities...),
			PackageExecution:                eval.PackageExecution,
		},
		Sockets: hitl.ActionSockets{
			SocketGrants:            append([]confine.SocketGrant(nil), eval.SocketGrants...),
			SocketScopes:            append([]string(nil), eval.SocketScopes...),
			SocketGrantStates:       append([]string(nil), eval.SocketGrantStates...),
			AuthorizedSocketDigests: append([]string(nil), eval.AuthorizedSocketDigests...),
		},
		Egress: hitl.ActionEgress{
			AuthorizedDirectIP:   eval.AuthorizedDirectIP,
			DirectIPRequested:    eval.DirectIPRequested,
			Visibility:           eval.DirectIPVisibility,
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

// capturePathTargets reads the mounted page and writes only into download_dir,
// so a capture without a download destination stays a read.
func capturePathTargets(args map[string]any) []hitl.NativePathTarget {
	targets := []hitl.NativePathTarget{}
	for _, file := range staticPageFiles(args) {
		targets = append(targets, hitl.NativePathTarget{Path: file})
	}
	if dir, _ := args["download_dir"].(string); strings.TrimSpace(dir) != "" {
		targets = append(targets, hitl.NativePathTarget{Path: strings.TrimSpace(dir), Write: true})
	}
	return targets
}
