package settings

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/ingestion"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

// RuleApprovalGate evaluates approval policy for permitted tool actions.
type RuleApprovalGate struct {
	store *ApprovalStore
	// grants holds explicit chat leases.
	grants *sessionGrants
	// quiets holds chat-keyed ask suppressions.
	quiets *askQuiets
	// sources are fixed at construction.
	sources Sources
}

// NewRuleApprovalGate constructs a settings-backed approval gate.
func NewRuleApprovalGate(store *ApprovalStore, sources Sources) hitl.ApprovalGate {
	return &RuleApprovalGate{
		store: store, grants: newSessionGrants(), quiets: newAskQuiets(),
		sources: sources.normalized(),
	}
}

// actionPolicy is the settings one action is judged by.
type actionPolicy struct {
	config          ApprovalConfig
	layers          ApprovalRuleLayers
	promptsDisabled bool
}

func (g *RuleApprovalGate) policyFor(ctx context.Context, action hitl.ProposedAction) actionPolicy {
	scope, ref := approvalScopeRef(action)
	cfg := g.store.EffectiveConfig(ref)
	return actionPolicy{
		config: cfg, layers: EffectiveApprovalRuleLayers(ctx, g.store, g.sources.ApprovalRules, scope, ref),
		promptsDisabled: promptsDisabled(cfg),
	}
}

// Evaluate applies enforcement before discretionary approval policy.
func (g *RuleApprovalGate) Evaluate(ctx context.Context, action hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	if g.store == nil {
		return &hitl.ApprovalResult{}, nil
	}
	return g.evaluate(ctx, action, g.policyFor(ctx, action)), nil
}

func (g *RuleApprovalGate) evaluate(ctx context.Context, action hitl.ProposedAction, policy actionPolicy) *hitl.ApprovalResult {
	cfg, layers := policy.config, policy.layers

	// The path resolver applies the same predicate, so no card offers what it refuses.
	if res := controlPlaneDenyResult(ctx, action); res != nil {
		return res
	}

	// Deny rules remain active when prompts are disabled.
	if rule, ok := denyRuleForLayers(layers, action); ok {
		res := deniedByRules(matchingDenyRules(layers, action), rule, commandTextForAction(action))
		res.DenySubject = coveredFile(rule, action)
		return res
	}

	if policy.promptsDisabled {
		return g.evaluateUnheldPathRules(action, cfg.Posture)
	}
	uncovered := withoutReviewedControlPlaneReads(ctx, action)
	facts, detections, matchedRules := g.factsForAction(uncovered, cfg, layers)
	verdict, decision := gate.Evaluate(facts, cfg.Posture)
	res := &hitl.ApprovalResult{Detections: detections}
	matches := approvalRuleMatches(matchedRules, commandTextForAction(action))
	called := hitl.ActionInvocation{Tool: cmp.Or(action.Invocation.EntryTool, action.Invocation.Tool)}
	for i, rule := range matchedRules {
		matches[i].CalledTool = rule.Category == ApprovalCategoryTool && matchedToolName(rule.Pattern, called) != ""
	}
	if verdict != gate.Ask {
		return res
	}
	asked := &hitl.ApprovalResult{Detections: detections, Decision: decision, MatchedRules: matches, Shown: hitl.ShowAction(uncovered)}
	if hitl.CurrentActionReviewCovers(action, asked) {
		return res
	}
	res = asked
	res.FileAccess = g.currentActionFileAccess(uncovered)
	res.HostResourceApproval = hostResourceAskPending(g, cfg, layers, action)
	if !facts.Leased && g.grants != nil && g.grants.hasExactActionSet(action.Scope.ChatSession()) {
		res.GrantDelta = "This action was not in the approved action set."
	}
	return res
}

func promptsDisabled(cfg ApprovalConfig) bool {
	return confine.BypassEnabled() || cfg.NeverAsk != nil && *cfg.NeverAsk
}

// evaluateUnheldPathRules asks the one question that turned-off approvals keep:
// deny rules go on holding, and outside the sandbox nothing holds these. The
// host-wide bypass asks nothing.
func (g *RuleApprovalGate) evaluateUnheldPathRules(action hitl.ProposedAction, posture gate.Posture) *hitl.ApprovalResult {
	res := &hitl.ApprovalResult{}
	if confine.BypassEnabled() || len(containmentFor(action).UnheldPathRules) == 0 {
		return res
	}
	verdict, decision := gate.Evaluate(gate.Facts{
		Stage: gate.StagePreSpawn,
		Ran: gate.ProducerContainment | gate.ProducerDetection | gate.ProducerLease | gate.ProducerRule |
			gate.ProducerConsent | gate.ProducerFilePath,
		Containment:               containmentFor(action),
		ExecutionCapabilityLeased: g.executionCapabilityCovers(action),
		LeasedExact:               g.actionExactLeaseCovers(g.effectiveConfig(action), action),
		Recoverable:               true,
	}, posture)
	if verdict != gate.Ask || hitl.CurrentActionReviewCovers(action, &hitl.ApprovalResult{Decision: decision}) {
		return res
	}
	res.Decision = decision
	return res
}

// deniedByRules renders an enforcement block with rule citations.
func deniedByRules(matches []ApprovalRule, primary ApprovalRule, command string) *hitl.ApprovalResult {
	if len(matches) == 0 {
		matches = []ApprovalRule{primary}
	}
	return &hitl.ApprovalResult{
		Denied: true, DenyCode: policycode.ApprovalRuleDenied,
		MatchedRules: approvalRuleMatches(matches, command),
	}
}

func approvalRuleMatches(rules []ApprovalRule, command string) []hitl.ApprovalRuleMatch {
	out := make([]hitl.ApprovalRuleMatch, 0, len(rules))
	for _, rule := range rules {
		match := hitl.ApprovalRuleMatch{
			Category: string(rule.Category), Pattern: rule.Pattern, Effect: string(rule.Effect),
			UnitID: rule.Source.UnitID, PackID: rule.Source.PackID, Scope: string(rule.Source.Scope), Folder: rule.Source.Folder,
		}
		if rule.Category == ApprovalCategoryCommand && command != "" {
			match.Command = command
		}
		out = append(out, match)
	}
	return out
}

// hostResourceAskPending reports an uncovered host-resource ask.
func hostResourceAskPending(g *RuleApprovalGate, cfg ApprovalConfig, layers ApprovalRuleLayers, action hitl.ProposedAction) bool {
	device, deviceOK := matchHostResourceRules(layers.Device, action.Resources.HostResources, action.Resources.HostResourceFamilies)
	project, projectOK := matchHostResourceRules(layers.Project, action.Resources.HostResources, action.Resources.HostResourceFamilies)
	if (!deviceOK || device.Effect != ApprovalEffectAsk) && (!projectOK || project.Effect != ApprovalEffectAsk) {
		return false
	}
	return !hostResourceGrantCovers(g, cfg.Grants, action)
}

func denyRuleForLayers(layers ApprovalRuleLayers, action hitl.ProposedAction) (ApprovalRule, bool) {
	if rules := effectiveDenyRulesForLayer(layers.Device, action); len(rules) > 0 {
		return rules[0], true
	}
	if rules := effectiveDenyRulesForLayer(layers.Project, action); len(rules) > 0 {
		return rules[0], true
	}
	return ApprovalRule{}, false
}

func matchingDenyRules(layers ApprovalRuleLayers, action hitl.ProposedAction) []ApprovalRule {
	var out []ApprovalRule
	for _, rules := range [][]ApprovalRule{layers.Device, layers.Project} {
		out = append(out, effectiveDenyRulesForLayer(rules, action)...)
	}
	return out
}

// ForgetSession drops all remembered approvals and quiets for a chat session.
func (g *RuleApprovalGate) ForgetSession(chatSessionID string) {
	if g.grants != nil {
		g.grants.forget(chatSessionID)
	}
	if g.quiets != nil {
		g.quiets.forget(chatSessionID)
	}
}

// PutAskQuiet installs a chat-keyed ask quiet. ttlSeconds 0 means until revoked.
func (g *RuleApprovalGate) PutAskQuiet(q hitl.AskQuiet, ttlSeconds int) (hitl.AskQuiet, bool) {
	if g == nil || g.quiets == nil {
		return hitl.AskQuiet{}, false
	}
	return g.quiets.put(q, ttlSeconds)
}

// AskQuietLive reports whether key is currently quieted for the chat.
func (g *RuleApprovalGate) AskQuietLive(chatSessionID, key string) (hitl.AskQuiet, bool) {
	if g == nil || g.quiets == nil {
		return hitl.AskQuiet{}, false
	}
	return g.quiets.live(chatSessionID, key)
}

// NoteAskQuietSuppressed increments the suppressed counter on a live quiet.
func (g *RuleApprovalGate) NoteAskQuietSuppressed(chatSessionID, key string) {
	if g == nil || g.quiets == nil {
		return
	}
	g.quiets.noteSuppressed(chatSessionID, key)
}

// ListAskQuiets returns live quiets for chat, or all chats when chat is empty.
func (g *RuleApprovalGate) ListAskQuiets(chatSessionID string) []hitl.AskQuiet {
	if g == nil || g.quiets == nil {
		return nil
	}
	return g.quiets.list(chatSessionID)
}

// RevokeAskQuiet drops one quiet by id. Returns false when unknown.
func (g *RuleApprovalGate) RevokeAskQuiet(id string) bool {
	if g == nil || g.quiets == nil {
		return false
	}
	return g.quiets.revoke(id)
}

// RevokeAskQuietInstalledBy drops a quiet only when its installing operation still identifies it.
func (g *RuleApprovalGate) RevokeAskQuietInstalledBy(id, operationID string) bool {
	if g == nil || g.quiets == nil {
		return false
	}
	return g.quiets.revokeInstalledBy(id, operationID)
}

// winningRule prefers deny over ask, then the most specific pattern, so
// specificity only decides which of several asks the card cites.
func winningRule(matches []ApprovalRule) (ApprovalRule, bool) {
	if len(matches) == 0 {
		return ApprovalRule{}, false
	}
	best := matches[0]
	for _, r := range matches[1:] {
		if rulePrecedenceLess(best, r) {
			best = r
		}
	}
	return best, true
}

// rulePrecedenceLess reports whether a loses to b: effect first, then specificity.
func rulePrecedenceLess(a, b ApprovalRule) bool {
	ae, _ := approvalEffectRank(a.Effect)
	be, _ := approvalEffectRank(b.Effect)
	if ae != be {
		return ae < be
	}
	return patternSpecificity(a.Pattern) < patternSpecificity(b.Pattern)
}

// patternSpecificity counts literal characters in a glob.
func patternSpecificity(pattern string) int {
	n := 0
	for _, r := range strings.TrimSpace(pattern) {
		if r != '*' && r != '?' {
			n++
		}
	}
	return n
}

// matchedRule is a rule that matches an action, and what of the action it matched.
type matchedRule struct {
	rule    ApprovalRule
	subject string
}

// byPrecedence puts the rule that wins first.
func byPrecedence(matches []matchedRule, less func(a, b ApprovalRule) bool) []matchedRule {
	slices.SortStableFunc(matches, func(a, b matchedRule) int {
		switch {
		case less(b.rule, a.rule):
			return -1
		case less(a.rule, b.rule):
			return 1
		}
		return 0
	})
	return matches
}

func matchingCommandRules(rules []ApprovalRule, units []string) []matchedRule {
	var matches []matchedRule
	for _, r := range rules {
		if r.Category != ApprovalCategoryCommand {
			continue
		}
		if i := slices.IndexFunc(units, func(unit string) bool { return MatchCommandPattern(unit, r.Pattern) }); i >= 0 {
			matches = append(matches, matchedRule{r, units[i]})
		}
	}
	return byPrecedence(matches, rulePrecedenceLess)
}

// matchCommandRules returns the winning rule and matching command unit.
func matchCommandRules(rules []ApprovalRule, units []string) (ApprovalRule, string, bool) {
	matches := matchingCommandRules(rules, units)
	if len(matches) == 0 {
		return ApprovalRule{}, "", false
	}
	return matches[0].rule, matches[0].subject, true
}

func matchingGeneralRules(rules []ApprovalRule, action hitl.ProposedAction) []matchedRule {
	var matches []matchedRule
	for _, r := range rules {
		if r.Category == ApprovalCategoryCommand || r.Category == ApprovalCategoryHostResource {
			continue
		}
		if ruleMatches(r, action) {
			matches = append(matches, matchedRule{r, generalRuleSubject(r, action)})
		}
	}
	return byPrecedence(matches, func(a, b ApprovalRule) bool { return generalRulePrecedenceLess(a, b, action) })
}

func matchGeneralRules(rules []ApprovalRule, action hitl.ProposedAction) (ApprovalEffect, ApprovalRule, bool) {
	matches := matchingGeneralRules(rules, action)
	if len(matches) == 0 {
		return "", ApprovalRule{}, false
	}
	return matches[0].rule.Effect, matches[0].rule, true
}

// generalRulePrecedenceLess keeps deny first, then ranks exact tools above
// globs and tool classes.
func generalRulePrecedenceLess(a, b ApprovalRule, action hitl.ProposedAction) bool {
	ae, _ := approvalEffectRank(a.Effect)
	be, _ := approvalEffectRank(b.Effect)
	if ae != be {
		return ae < be
	}
	if a.Category == ApprovalCategoryTool && b.Category == ApprovalCategoryTool {
		ar, br := toolMatchRank(a, action), toolMatchRank(b, action)
		if ar != br {
			return ar < br
		}
	}
	return rulePrecedenceLess(a, b)
}

// toolMatchRank ranks exact names above globs and tool classes, and a rule
// about a program's stage above one that also covers the tool that ran it.
func toolMatchRank(r ApprovalRule, action hitl.ProposedAction) int {
	pattern, tool := strings.TrimSpace(r.Pattern), matchedToolName(r.Pattern, action.Invocation)
	rank := 0
	switch {
	case pattern == tool:
		rank = 2
	case matchGlob(pattern, tool):
		rank = 1
	}
	if matchedEntryName(pattern, action.Invocation) == "" {
		rank += 3
	}
	return rank
}

// matchedEntryName is the name by which a rule covers the tool or the check
// that ran a stage. It is empty for a rule about the stage alone.
func matchedEntryName(pattern string, invocation hitl.ActionInvocation) string {
	return matchedToolName(pattern, hitl.ActionInvocation{Tool: invocation.EntryTool, ActionEntry: hitl.ActionEntry{Check: invocation.Check}})
}

func matchingHostResourceRules(rules []ApprovalRule, subjects []string) []matchedRule {
	var matches []matchedRule
	for _, r := range rules {
		if r.Category != ApprovalCategoryHostResource {
			continue
		}
		if i := slices.IndexFunc(subjects, func(subject string) bool { return matchGlob(r.Pattern, subject) }); i >= 0 {
			matches = append(matches, matchedRule{r, subjects[i]})
		}
	}
	return byPrecedence(matches, rulePrecedenceLess)
}

// EvaluateHostResourceSubjects resolves policy across resource IDs and families.
func EvaluateHostResourceSubjects(rules []ApprovalRule, subjects []string) (ApprovalEffect, ApprovalRule, bool) {
	matches := matchingHostResourceRules(rules, subjects)
	if len(matches) == 0 {
		return "", ApprovalRule{}, false
	}
	return matches[0].rule.Effect, matches[0].rule, true
}

// ExactHostResourceRule returns the rule stored for one resource ID.
func ExactHostResourceRule(rules []ApprovalRule, resourceID string) (ApprovalEffect, bool) {
	var matches []ApprovalRule
	for _, rule := range rules {
		if rule.Category == ApprovalCategoryHostResource && rule.Pattern == resourceID {
			matches = append(matches, rule)
		}
	}
	rule, ok := winningRule(matches)
	return rule.Effect, ok
}

func matchHostResourceRules(rules []ApprovalRule, ids, families []string) (ApprovalRule, bool) {
	subjects := append(append([]string(nil), ids...), families...)
	_, rule, ok := EvaluateHostResourceSubjects(rules, subjects)
	return rule, ok
}

func ruleMatches(r ApprovalRule, action hitl.ProposedAction) bool {
	switch r.Category {
	case ApprovalCategoryTool:
		return matchedToolName(r.Pattern, action.Invocation) != ""
	case ApprovalCategoryMCP:
		if !ingestion.IsMCPToolName(strings.TrimSpace(action.Invocation.Tool)) {
			return false
		}
		if action.Resources.ApprovalCategory == string(ApprovalCategoryMCP) && strings.TrimSpace(action.Resources.ApprovalSubject) != "" {
			return matchGlob(r.Pattern, strings.TrimSpace(action.Resources.ApprovalSubject))
		}
		return false
	case ApprovalCategoryPath:
		return pathRuleCoversAction(r, action)
	case ApprovalCategoryHostResource:
		for _, id := range append(append([]string(nil), action.Resources.HostResources...), action.Resources.HostResourceFamilies...) {
			if matchGlob(r.Pattern, id) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// checkRuleName is how a saved tool rule names the commands of a check, from
// when checks were a tool of their own.
const checkRuleName = "verify"

// A form-specific rule follows only the bound command. Other forms of
// the operation may have different effects.
func matchedToolName(pattern string, invocation hitl.ActionInvocation) string {
	pattern = strings.TrimSpace(pattern)
	identities := append([]commandIdentity{{strings.TrimSpace(invocation.Tool), invocation.NativeCommand}}, installedIdentities(invocation)...)
	var names, bound []string
	for _, identity := range identities {
		operations, err := toolcontract.OperationNames(identity.tool)
		if err != nil {
			operations = []string{identity.tool}
		}
		names = append(append(names, operations...), identity.command)
		bound = append(bound, identity.tool, identity.command)
	}
	if invocation.Row != nil {
		names = append(names, invocation.Row.ReleasedTools...)
	}
	names = append(names, invocation.EntryTool)
	if invocation.Check {
		names = append(names, checkRuleName)
	}
	for _, name := range names {
		if name != "" && (pattern == name || matchGlob(pattern, name)) {
			return name
		}
	}
	for _, name := range append(bound, invocation.EntryTool) {
		if name != "" && pattern == ToolClassWrite && toolWritesFiles(name, invocation.Args) {
			return name
		}
	}
	if pattern == ToolClassWrite && writesFile(invocation) {
		return invocation.Tool
	}
	return ""
}

// writesFile reports whether the action writes a file. A row change states its
// own files.
func writesFile(invocation hitl.ActionInvocation) bool {
	if invocation.Row == nil {
		return IsPathMutatingTool(invocation.Tool)
	}
	return slices.ContainsFunc(invocation.Row.Files, func(file hitl.NativePathTarget) bool { return file.Write })
}

// commandIdentity is the tool a command runs as and the command's own name.
type commandIdentity struct{ tool, command string }

// installedIdentities are those of the host's own commands that the installed
// programs of an external launch may run as. Any other program has none: its
// name is not a host tool's, whatever it spells.
func installedIdentities(invocation hitl.ActionInvocation) []commandIdentity {
	if !toolcontract.IsExternalLaunchForm(invocation.NativeCommand) {
		return nil
	}
	var identities []commandIdentity
	for _, stage := range invocation.BoundStages {
		for _, name := range commandprogram.InstalledCommands(stage.Argv).Names {
			tool, err := commandprogram.StageTool(name)
			if err != nil || tool == "" {
				tool = name
			}
			identities = append(identities, commandIdentity{tool, name})
		}
	}
	return identities
}

// unreadStart is the program of an external launch that starts a command which its
// words do not name, where a layer has a rule on a command.
func unreadStart(layers ApprovalRuleLayers, invocation hitl.ActionInvocation) *gate.UnreadStart {
	start := gate.UnreadStart{
		PersonRule:  slices.ContainsFunc(layers.Device, isCommandRule),
		ProjectRule: slices.ContainsFunc(layers.Project, isCommandRule),
	}
	if !toolcontract.IsExternalLaunchForm(invocation.NativeCommand) || !start.PersonRule && !start.ProjectRule {
		return nil
	}
	for _, stage := range invocation.BoundStages {
		if start.Program = commandprogram.InstalledCommands(stage.Argv).Unread; start.Program != "" {
			return &start
		}
	}
	return nil
}

// isCommandRule reports a rule on a command: on its words, or on the tool or the
// name of one of the host's own commands.
func isCommandRule(rule ApprovalRule) bool {
	if rule.Category != ApprovalCategoryTool {
		return rule.Category == ApprovalCategoryCommand
	}
	pattern := strings.TrimSpace(rule.Pattern)
	return slices.ContainsFunc(commandprogram.CommandNames(), func(name string) bool {
		tool, err := commandprogram.StageTool(name)
		return pattern == name || matchGlob(pattern, name) || err == nil && tool != "" && (pattern == tool || matchGlob(pattern, tool))
	})
}

// ToolClassWrite is the approval-rule pattern naming every call that writes files.
const ToolClassWrite = "write"

// toolWritesFiles reads the call's declared effect from toolcontract.WritesFiles.
func toolWritesFiles(tool string, args map[string]any) bool {
	return toolcontract.WritesFiles(tool, args)
}

// matchGlob supports recursive path patterns.
func matchGlob(pattern, value string) bool {
	if strings.TrimSpace(pattern) == "*" {
		return true
	}
	return pathglob.Match(pattern, value)
}

// controlPlaneDenyResult blocks a declared path inside the host's own state
// tree. Command tools declare no paths here; confinement answers for them.
func controlPlaneDenyResult(ctx context.Context, action hitl.ProposedAction) *hitl.ApprovalResult {
	if IsCommandToolName(action.Invocation.Tool) && action.Invocation.NativePathTargets == nil {
		return nil
	}
	for _, target := range action.FileTargets() {
		f, pathWrite := target.Path, target.Write
		if strings.TrimSpace(f) == "" || !filepath.IsAbs(f) {
			continue
		}
		path := f
		access := pathgrant.AccessRead
		if pathWrite {
			access = pathgrant.AccessWrite
		}
		var code policycode.Code
		if _, subErr := pathgrant.FileToolSubject(action.Invocation.Tool, path, access, nil); pathgrant.IsPathTooLong(subErr) {
			code = policycode.SandboxPathTooLong
		} else if (pathWrite || !exactControlPlaneRead(ctx, path)) &&
			confine.ControlPlanePathDenied(path, pathWrite, action.Scope.SessionScratchRoot, action.Scope.SessionOutputRoot) {
			code = policycode.SandboxControlPlaneDenied
		}
		if !code.IsZero() {
			return &hitl.ApprovalResult{Denied: true, DenyCode: code, DenySubject: path}
		}
	}
	return nil
}
