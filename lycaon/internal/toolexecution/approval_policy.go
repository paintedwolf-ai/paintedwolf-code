package toolexecution

import (
	"context"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/recordrelations"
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

// CommandEffects delegates to the underlying profile policy engine.
func (p *ApprovalPolicyEngine) CommandEffects(ctx context.Context, profileID string) (toolcontract.CommandEffects, error) {
	if p == nil || p.profile == nil {
		return 0, nil
	}
	return p.profile.CommandEffects(ctx, profileID)
}

// ProfileRecordsReach delegates to the underlying profile policy engine.
func (p *ApprovalPolicyEngine) ProfileRecordsReach(
	ctx context.Context,
	sessionID string,
	profileID string,
	topology recordrelations.Topology,
) (recordrelations.Reach, bool) {
	if p == nil || p.profile == nil {
		return recordrelations.Reach{}, false
	}
	return p.profile.ProfileRecordsReach(ctx, sessionID, profileID, topology)
}

// PinnedRecordsReach delegates to the underlying profile policy engine; it
// describes what a turn is shown and grants nothing.
func (p *ApprovalPolicyEngine) PinnedRecordsReach(
	ctx context.Context,
	sessionID string,
	profileID string,
	topology recordrelations.Topology,
) (recordrelations.Reach, bool) {
	if p == nil || p.profile == nil {
		return recordrelations.Reach{}, false
	}
	return p.profile.PinnedRecordsReach(ctx, sessionID, profileID, topology)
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
	if approval.Required() && !hitl.CurrentActionReviewCovers(action, approval) {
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
	eval.ActionEntry = tc.Invocation.ActionEntry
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
	if targets := nativePathTargetsFromArgs(tool, args, native); targets != nil {
		return targetPaths(targets)
	}
	if toolcontract.IsClass(tool, toolcontract.ClassCommandSurface) {
		return commandStreamFiles(args)
	}
	if toolcontract.IsClass(tool, toolcontract.ClassStaticPageTarget) {
		return staticPageFiles(args)
	}
	return toolschema.PathArgumentValues(declared, args)
}

func targetPaths(targets []hitl.NativePathTarget) []string {
	files := make([]string, 0, len(targets))
	for _, target := range targets {
		files = append(files, target.Path)
	}
	return files
}

// invocationFiles and invocationTargets name the files of a row change as its
// service states them, and those of any other call as its arguments do.
func invocationFiles(tool string, args map[string]any, inv tools.Invocation) []string {
	if inv.Row != nil {
		return targetPaths(inv.Row.Files)
	}
	return filesFromArgs(tool, args, inv.PathArguments, inv.NativeOperation)
}

func invocationTargets(tool string, args map[string]any, inv tools.Invocation) []hitl.NativePathTarget {
	if inv.Row != nil {
		return slices.Clone(inv.Row.Files)
	}
	return nativePathTargetsFromArgs(tool, args, inv.NativeOperation)
}

// nativePathTargetsFromArgs consumes the owner-bound projection. It never
// guesses file operands from an argv word or a command's help prose.
func nativePathTargetsFromArgs(tool string, args map[string]any, native *toolcontract.BoundOperation) []hitl.NativePathTarget {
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
			targets = append(targets, hitl.NativePathTarget{Path: path, NamesOnly: native != nil && native.NamesOnly()})
		}
	}
	for _, path := range paths.Inputs {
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

// onlyReads is the operation's own declaration; an undeclared action may do more.
func onlyReads(native *toolcontract.BoundOperation) bool {
	return native != nil && native.OnlyReads()
}

// commandStreamFiles reads redirection paths from the plan and the files that
// input redirects of compound commands read. A plan that does not parse cannot run.
func commandStreamFiles(args map[string]any) []string {
	var files []string
	add := func(path string) {
		if path != "" && !slices.Contains(files, path) {
			files = append(files, path)
		}
	}
	if plan, err := commandsurface.ParsePlan(args); err == nil {
		for _, path := range plan.WritePaths() {
			add(path)
		}
		for _, path := range plan.ReadPaths() {
			add(path)
		}
	}
	if raw, ok := args["command"].(string); ok && strings.TrimSpace(raw) != "" {
		for _, path := range commandsurface.StaticInputFiles(context.Background(), raw) {
			add(path)
		}
	}
	return files
}

// proposedActionFromPolicy builds the gate input, stamping Contained from the
// same confine request the executor's spawn path will apply.
func proposedActionFromPolicy(eval platform.PolicyContext) hitl.ProposedAction {
	confReq := normalizedPolicyConfineRequestFromParts(eval.ConfineRequest, eval.ProjectDir, eval.DirectIP.Requested, eval.DirectIP.Authorized)
	files := filesFromArgs(eval.ToolName, eval.ToolArgs, eval.PathArguments, eval.NativeOperation)
	if eval.Row != nil {
		files = targetPaths(eval.Row.Files)
	}
	var command string
	if eval.NativeOperation != nil {
		command = eval.NativeOperation.Command()
	}
	return hitl.ProposedAction{
		Mutations: callMutations(confReq, eval.Row, eval.ProjectDir),
		Invocation: hitl.ActionInvocation{
			Row:                 eval.Row,
			NativeInputs:        eval.NativeInputs,
			Tool:                eval.ToolName,
			ActionEntry:         eval.ActionEntry,
			NativeCommand:       command,
			BoundStages:         toolcontract.CloneExecutionStages(eval.BoundStages),
			Args:                eval.ToolArgs,
			Files:               append(files, policyWritePaths(confReq)...),
			EntryFiles:          append(append([]string(nil), eval.EntryFiles...), policyWritePaths(confReq)...),
			ResolvedFiles:       append(append([]string(nil), eval.ResolvedFiles...), policyWritePaths(confReq)...),
			NativePathTargets:   slices.Clone(eval.NativePathTargets),
			ApprovedFileAccess:  append([]pathgrant.Path(nil), eval.ApprovedFileAccess...),
			CurrentActionReview: eval.CurrentActionReview,
			ActionID:            eval.ActionID,
			OnlyReads:           onlyReads(eval.NativeOperation),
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
			Folders:            eval.Folders,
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
			SocketScopes:            maps.Clone(eval.SocketScopes),
			AuthorizedSocketDigests: append([]string(nil), eval.AuthorizedSocketDigests...),
		},
		Egress: hitl.ActionEgress{
			AuthorizedDirectIP:   eval.DirectIP.Authorized,
			DirectIPRequested:    eval.DirectIP.Requested,
			Visibility:           eval.DirectIP.Visibility,
			DeclaredDestinations: append([]string(nil), eval.DirectIP.DeclaredDestinations...),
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
	if approval.DenyReadAsks {
		data["exact_read_asks"] = true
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

// EntryApprovalFiles gives the absolute place of each file the call names, as it
// names it. An entry without a place remains empty.
func EntryApprovalFiles(tool string, args map[string]any, tc tools.ToolContext) []string {
	files := invocationFiles(tool, args, tc.Invocation)
	if len(files) == 0 {
		return nil
	}
	entries := make([]string, len(files))
	for i, path := range files {
		if abs, err := tools.ApprovalFilePath(tc, path); err == nil {
			entries[i] = abs
		}
	}
	return entries
}

// ResolvedApprovalFiles follows the links in each of EntryApprovalFiles.
// Unresolved entries remain empty so partial resolution cannot widen a grant.
func ResolvedApprovalFiles(tool string, args map[string]any, tc tools.ToolContext) []string {
	resolved := EntryApprovalFiles(tool, args, tc)
	for i, entry := range resolved {
		if entry != "" {
			resolved[i] = fspath.CanonicalPath(entry)
		}
	}
	return resolved
}

// preparePolicyWrite adds the exact agent-policy path to the normal approval ask.
func (e *Boundary) preparePolicyWrite(tc *tools.ToolContext, path string) error {
	if e.Metadata.policy == nil || e.Approvals.approvalGate == nil || e.Approvals.checkpointMgr == nil {
		return fmt.Errorf("file change approval is not configured")
	}
	grant := confine.NewProtectedPathGrant(path)
	if _, err := confine.ValidatePolicyWriteGrants([]confine.ProtectedPathGrant{grant}, tools.ConfineRootsForAction(*tc)); err != nil {
		return err
	}
	tc.Files.PolicyWriteGrants = append(tc.Files.PolicyWriteGrants, grant)
	return nil
}

// policyWriteTargets classifies the approved policy grants for the gate.
func policyWriteTargets(req confine.Request, projectDir string) []hitl.AgentPolicyTarget {
	var out []hitl.AgentPolicyTarget
	for _, path := range policyWritePaths(req) {
		if target, ok := hitl.AgentPolicyTargetFor(path, projectDir, req.Roots...); ok {
			out = append(out, target)
		}
	}
	return out
}

// agentPolicyTargets adds the agent-policy files that a row change writes.
func agentPolicyTargets(req confine.Request, row *hitl.RowOperation, projectDir string) []hitl.AgentPolicyTarget {
	out := policyWriteTargets(req, projectDir)
	if row == nil {
		return out
	}
	for _, file := range row.Files {
		if target, ok := hitl.AgentPolicyTargetFor(file.Path, projectDir, req.Roots...); ok && file.Write && !slices.Contains(out, target) {
			out = append(out, target)
		}
	}
	return out
}

// callMutations is what a call changes as far as it is known before the call runs.
func callMutations(req confine.Request, row *hitl.RowOperation, projectDir string) hitl.ActionMutations {
	var out hitl.ActionMutations
	if row != nil {
		out = row.Content
	}
	out.AgentPolicy = agentPolicyTargets(req, row, projectDir)
	return out
}

func policyWritePaths(req confine.Request) []string {
	paths := make([]string, 0, len(req.PolicyWriteGrants))
	for _, grant := range req.PolicyWriteGrants {
		// The settings folder stands for each settings file and folder in it.
		if settings := confine.OverlaySettings(grant.ResolvedPath, req.Roots...); grant.Subtree && len(settings) > 0 {
			paths = append(paths, settings...)
			continue
		}
		paths = append(paths, grant.ResolvedPath)
	}
	return paths
}
