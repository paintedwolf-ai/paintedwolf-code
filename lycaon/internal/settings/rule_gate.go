package settings

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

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
		promptsDisabled: confine.BypassEnabled() || (cfg.NeverAsk != nil && *cfg.NeverAsk),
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
		return deniedByRules(
			matchingDenyRules(layers, action), rule, commandTextForAction(action),
		)
	}

	if policy.promptsDisabled {
		return &hitl.ApprovalResult{}
	}
	uncovered := withoutReviewedControlPlaneReads(ctx, action)
	facts, detections, matchedRules := g.factsForAction(uncovered, cfg, layers)
	verdict, decision := gate.Evaluate(facts, cfg.Posture)
	res := &hitl.ApprovalResult{Detections: detections}
	matches := approvalRuleMatches(matchedRules, commandTextForAction(action))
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
			UnitID: rule.Source.UnitID, PackID: rule.Source.PackID, Scope: string(rule.Source.Scope),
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

// matchCommandRules returns the winning rule and matching command unit.
func matchCommandRules(rules []ApprovalRule, units []string) (ApprovalRule, string, bool) {
	var matches []ApprovalRule
	matchedBy := make(map[string]string, len(rules))
	for _, r := range rules {
		if r.Category != ApprovalCategoryCommand {
			continue
		}
		for _, unit := range units {
			if !MatchCommandPattern(unit, r.Pattern) {
				continue
			}
			matches = append(matches, r)
			matchedBy[r.Pattern] = unit
			break
		}
	}
	rule, ok := winningRule(matches)
	if !ok {
		return ApprovalRule{}, "", false
	}
	return rule, matchedBy[rule.Pattern], true
}

func matchGeneralRules(rules []ApprovalRule, action hitl.ProposedAction) (ApprovalEffect, ApprovalRule, bool) {
	var matches []ApprovalRule
	for _, r := range rules {
		if r.Category == ApprovalCategoryCommand || r.Category == ApprovalCategoryHostResource {
			continue
		}
		if ruleMatches(r, action) {
			matches = append(matches, r)
		}
	}
	if len(matches) == 0 {
		return "", ApprovalRule{}, false
	}
	best := matches[0]
	for _, r := range matches[1:] {
		if generalRulePrecedenceLess(best, r, action) {
			best = r
		}
	}
	return best.Effect, best, true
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

func toolMatchRank(r ApprovalRule, action hitl.ProposedAction) int {
	pattern, tool := strings.TrimSpace(r.Pattern), strings.TrimSpace(action.Invocation.Tool)
	switch {
	case pattern == tool:
		return 2
	case matchGlob(pattern, tool):
		return 1
	default:
		return 0
	}
}

// EvaluateHostResourceSubjects resolves policy across resource IDs and families.
func EvaluateHostResourceSubjects(rules []ApprovalRule, subjects []string) (ApprovalEffect, ApprovalRule, bool) {
	var matches []ApprovalRule
	for _, rule := range rules {
		if rule.Category != ApprovalCategoryHostResource {
			continue
		}
		for _, subject := range subjects {
			if matchGlob(rule.Pattern, subject) {
				matches = append(matches, rule)
				break
			}
		}
	}
	rule, ok := winningRule(matches)
	if !ok {
		return "", ApprovalRule{}, false
	}
	return rule.Effect, rule, true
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
		entry := action.Invocation.EntryTool
		return matchToolPattern(r.Pattern, action.Invocation.Tool, action.Invocation.Args) || entry != "" && matchToolPattern(r.Pattern, entry, action.Invocation.Args)
	case ApprovalCategoryMCP:
		if !ingestion.IsMCPToolName(strings.TrimSpace(action.Invocation.Tool)) {
			return false
		}
		if action.Resources.ApprovalCategory == string(ApprovalCategoryMCP) && strings.TrimSpace(action.Resources.ApprovalSubject) != "" {
			return matchGlob(r.Pattern, strings.TrimSpace(action.Resources.ApprovalSubject))
		}
		return false
	case ApprovalCategoryPath:
		matches := func(f string) bool { return matchGlob(r.Pattern, f) }
		if slices.ContainsFunc(action.Invocation.Files, func(f string) bool { return matches(f) || matches(filepath.Base(f)) }) {
			return true
		}
		// A pattern without a folder already met every base name.
		return strings.Contains(r.Pattern, "/") && slices.ContainsFunc(filesInRoots(action), matches)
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

// filesInRoots returns each file's path inside the folders the action works in,
// so a rule on such a path holds however the tool spells the file.
func filesInRoots(action hitl.ProposedAction) []string {
	files := action.Invocation.Files
	if len(action.Invocation.ResolvedFiles) == len(files) {
		files = action.Invocation.ResolvedFiles
	}
	var inside []string
	for _, root := range workspaceRoots(action) {
		root = canonicalApprovalPath(root)
		for _, file := range files {
			if file = canonicalApprovalPath(file); file != root && pathUnder(file, root) {
				inside = append(inside, strings.TrimPrefix(file, root+"/"))
			}
		}
	}
	return inside
}

func matchToolPattern(pattern, tool string, args map[string]any) bool {
	pattern = strings.TrimSpace(pattern)
	tool = strings.TrimSpace(tool)
	if pattern == "" || tool == "" {
		return false
	}
	if pattern == tool {
		return true
	}
	if matchGlob(pattern, tool) {
		return true
	}
	return pattern == ToolClassWrite && toolWritesFiles(tool, args)
}

// ToolClassWrite is the approval-rule pattern naming every call that writes files.
const ToolClassWrite = "write"

// toolWritesFiles reads the call's contract. A tool the catalog lists for a path
// it writes counts too, unless its contract ties the write to an argument.
func toolWritesFiles(tool string, args map[string]any) bool {
	contract, _ := toolcontract.Lookup(tool)
	return contract.WritesFiles(args) || contract.FileChangeWhenArg == "" && IsPathMutatingTool(tool)
}

// matchGlob supports recursive path patterns.
func matchGlob(pattern, value string) bool {
	if strings.TrimSpace(pattern) == "*" {
		return true
	}
	return pathglob.Match(pattern, value)
}

// Tools omitted from pathMutatingSet are treated as read-only.
var pathMutatingSet = tierSet(pathMutatingTools)

// IsPathMutatingTool reports whether a tool writes a path its own arguments
// declare.
func IsPathMutatingTool(tool string) bool {
	_, ok := pathMutatingSet[strings.TrimSpace(tool)]
	return ok
}

// controlPlaneDenyResult blocks a declared path inside the host's own state
// tree. Command tools declare no paths here; confinement answers for them.
func controlPlaneDenyResult(ctx context.Context, action hitl.ProposedAction) *hitl.ApprovalResult {
	if IsCommandToolName(action.Invocation.Tool) && action.Invocation.NativePathTargets == nil {
		return nil
	}
	write := IsPathMutatingTool(action.Invocation.Tool)
	for i, f := range action.Invocation.Files {
		pathWrite := write
		if action.Invocation.NativePathTargets != nil && i < len(action.Invocation.NativePathTargets) {
			pathWrite = action.Invocation.NativePathTargets[i].Write
		}
		path := strings.TrimSpace(f)
		if !filepath.IsAbs(path) {
			continue
		}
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
