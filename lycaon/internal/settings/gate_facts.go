package settings

import (
	"cmp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/ingestion"
	"github.com/lycaon/lycaon/internal/sensitivepath"
)

// DetectionSource supplies posture-filtered detection matches.
type DetectionSource interface {
	MatchAction(action hitl.ProposedAction, posture gate.Posture) (hitl.DetectionMatch, bool)
}

// MCPToolPinSource reports tool-definition drift.
type MCPToolPinSource interface {
	ToolDefinitionChanged(toolName string) bool
}

// Sources are the approval gate's fact producers.
type Sources struct {
	// Detections supplies additive approval matches.
	Detections func() DetectionSource
	// Pins reports MCP tool-definition drift.
	Pins MCPToolPinSource
	// Locations supplies sensitive-path matches.
	Locations *sensitivepath.Catalog
	// ApprovalRules supplies trust-gated extension rules.
	ApprovalRules ApprovalRuleCatalogSource
}

// A nil Detections source remains an unreported producer.
func (s Sources) normalized() Sources {
	if s.Pins == nil {
		s.Pins = inertPins{}
	}
	if s.ApprovalRules == nil {
		s.ApprovalRules = inertApprovalRules{}
	}
	return s
}

type inertPins struct{}

func (inertPins) ToolDefinitionChanged(string) bool { return false }

// factsForAction assembles pre-spawn facts and their citations.
func (g *RuleApprovalGate) factsForAction(
	action hitl.ProposedAction, cfg ApprovalConfig, layers ApprovalRuleLayers,
) (gate.Facts, *hitl.DetectionMatch, []ApprovalRule) {
	var citation *hitl.DetectionMatch
	facts := gate.Facts{
		Stage: gate.StagePreSpawn,
		Ran: gate.ProducerContainment | gate.ProducerLease | gate.ProducerRule |
			gate.ProducerConsent | gate.ProducerFilePath,
		Containment:   containmentFor(action),
		ProcessAccess: action.Execution.ProcessAccess,
		Recoverable:   ClassifyTier(action) != TierIrreversible,
	}
	if action.Mutations.RecoveryLoss {
		facts.Ran |= gate.ProducerApprovalRequest
		facts.ApprovalRequest = &gate.ApprovalRequest{Count: 1}
		facts.Recoverable = false
	}
	facts.ExecutionCapabilityLeased = g.executionCapabilityCovers(action)
	facts.AgentPolicyPaths = hitl.AgentPolicyPaths(action.Mutations.AgentPolicy)
	// Preserve the distinction between absent and empty detection results.
	var detections DetectionSource
	if read := g.sources.Detections; read != nil {
		detections = read()
	}
	if detections != nil {
		facts.Ran |= gate.ProducerDetection
		if m, ok := detections.MatchAction(action, cfg.Posture); ok {
			facts.Detection = detectionFact(m)
			citation = &m
		}
	}
	if action.Execution.PackageExecution != nil {
		facts.Ran |= gate.ProducerPackageExecution
		facts.PackageExecution = packageExecutionFact(action)
	}

	// Action, host-resource, and granted-path leases cover separate authority.
	actionLeased := g.actionLeaseCovers(cfg, action)
	hostCovered := len(action.Resources.HostResources) == 0 || hostResourceGrantCovers(g, cfg.Grants, action)
	facts.Leased = actionLeased && hostCovered
	facts.LeasedExact = g.actionExactLeaseCovers(cfg, action)
	facts.LeasedPackage = g.actionPackageLeaseCovers(cfg, action)
	facts.FileLeased = g.fileAccessCoversTargets(cfg.Grants, action)
	facts.AgentPolicyLeased = agentPolicyGrantCovers(g, action, cfg.Posture)
	var matchedRules []ApprovalRule
	for _, rules := range [][]ApprovalRule{layers.Device, layers.Project} {
		matches, primary := effectiveAskRulesForLayer(rules, action, actionLeased, hostCovered)
		matchedRules = append(matchedRules, matches...)
		if facts.UserRule == nil && primary != nil {
			facts.UserRule = primary
		}
	}
	facts.File = g.declaredFileTarget(cfg, action)
	if tool := strings.TrimSpace(action.Invocation.Tool); ingestion.IsMCPToolName(tool) {
		facts.MCP = &gate.MCPCall{Tool: tool}
		if g.sources.Pins.ToolDefinitionChanged(tool) {
			facts.Consent = &gate.Consent{Tool: tool, DefinitionChanged: true}
		}
	}
	return facts, citation, matchedRules
}

func packageExecutionFact(action hitl.ProposedAction) *gate.PackageExecution {
	if action.Execution.PackageExecution == nil {
		return nil
	}
	source := action.Execution.PackageExecution
	out := &gate.PackageExecution{
		Manager: source.Manager, Operation: string(source.Operation),
	}
	for _, pkg := range source.Packages {
		version := pkg.ResolvedVersion
		if version == "" {
			version = pkg.RequestedVersion
		}
		out.Packages = append(out.Packages, gate.PackageIdentity{
			System: pkg.System, Name: pkg.Name, Version: version, AgeDays: pkg.AgeDays,
			Status: pkg.Status, SourceRepository: pkg.SourceRepository,
			VerifiedAttestation: pkg.VerifiedAttestation,
		})
	}
	return out
}

func effectiveAskRulesForLayer(
	rules []ApprovalRule,
	action hitl.ProposedAction,
	actionLeased, hostCovered bool,
) ([]ApprovalRule, *gate.UserRule) {
	var matches []ApprovalRule
	var primary *gate.UserRule
	if rule, subject, ok := askPolicyRuleFor(rules, action, actionLeased, hostCovered); ok {
		matches = append(matches, rule)
		fact := gate.UserRule{Category: string(rule.Category), Pattern: rule.Pattern, Subject: subject}
		primary = &fact
		matches = append(matches, asksBeside(rules, action, rule)...)
	}
	if !hostCovered {
		if rule, ok := matchHostResourceRules(rules, action.Resources.HostResources, action.Resources.HostResourceFamilies); ok &&
			rule.Effect == ApprovalEffectAsk && !containsApprovalRule(matches, rule) {
			matches = append(matches, rule)
			if primary == nil {
				fact := gate.UserRule{
					Category: string(rule.Category), Pattern: rule.Pattern,
					Subject: strings.Join(action.Resources.HostResources, ", "),
				}
				primary = &fact
			}
		}
	}
	return matches, primary
}

// asksBeside are the ask rules that an answer about first leaves open: those
// about commands the action may run as that first does not cover.
func asksBeside(rules []ApprovalRule, action hitl.ProposedAction, first ApprovalRule) []ApprovalRule {
	var beside []ApprovalRule
	for open := commandsLeftBy(first, action, launchCommands(action.Invocation)); len(open) > 0; {
		var asks []ApprovalRule
		for _, rule := range rules {
			if rule.Category == ApprovalCategoryTool && rule.Effect == ApprovalEffectAsk && len(commandsLeftBy(rule, action, open)) < len(open) {
				asks = append(asks, rule)
			}
		}
		_, next, ok := matchGeneralRules(asks, action)
		if !ok {
			break
		}
		beside, open = append(beside, next), commandsLeftBy(next, action, open)
	}
	return beside
}

// commandsLeftBy are the commands that rule does not cover. A rule about the
// tool that ran the action, or about anything but a tool, covers them all.
func commandsLeftBy(rule ApprovalRule, action hitl.ProposedAction, commands []commandIdentity) []commandIdentity {
	if rule.Category != ApprovalCategoryTool || matchedEntryName(rule.Pattern, action.Invocation) != "" {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(commands), func(command commandIdentity) bool {
		return matchedToolName(rule.Pattern, hitl.ActionInvocation{Tool: command.tool, NativeCommand: command.command}) != ""
	})
}

func containsApprovalRule(rules []ApprovalRule, candidate ApprovalRule) bool {
	for _, rule := range rules {
		if rule.Category == candidate.Category && rule.Pattern == candidate.Pattern &&
			rule.Effect == candidate.Effect && rule.Source == candidate.Source {
			return true
		}
	}
	return false
}

// containmentFor subtracts authorized network capabilities from boundary facts.
func containmentFor(action hitl.ProposedAction) gate.Containment {
	c := gate.Containment{
		ProcessControl: action.Execution.Contained.ProcessControl, CredentialStore: action.Execution.Contained.CredentialStore, HostExecution: action.Execution.Contained.HostExecution,
		SpawnsProcess:     isProcessSpawningTool(action.Invocation.Tool),
		FSJailed:          action.Execution.Contained.FSJailed,
		Egress:            action.Execution.Contained.Egress,
		DirectIP:          action.Execution.Contained.DirectIP || action.Execution.Contained.Egress == hitl.ContainedEgressDirectIP,
		SocketCount:       action.Execution.Contained.SocketCount,
		SocketPathsDigest: action.Execution.Contained.SocketPathsDigest,
	}
	if action.Egress.AuthorizedDirectIP {
		c.DirectIP = false
	}
	if c.SocketCount == len(action.Sockets.SocketGrants) && c.SocketPathsDigest == confine.SocketPathsDigest(action.Sockets.SocketGrants) {
		authorized := make(map[string]bool, len(action.Sockets.AuthorizedSocketDigests))
		for _, digest := range action.Sockets.AuthorizedSocketDigests {
			authorized[digest] = true
		}
		var uncovered []confine.SocketGrant
		for _, grant := range action.Sockets.SocketGrants {
			if !authorized[confine.SocketPathsDigest([]confine.SocketGrant{grant})] {
				uncovered = append(uncovered, grant)
			}
		}
		c.SocketCount = len(uncovered)
		c.SocketPathsDigest = confine.SocketPathsDigest(uncovered)
	}
	return c
}

func detectionFact(m hitl.DetectionMatch) *gate.Match {
	return &gate.Match{
		PackID:    m.PackID,
		RuleID:    m.RuleID,
		RuleTitle: m.RuleTitle,
		Level:     m.Level,
		// Untagged matches use the stricter interpretation.
		External:      m.External || !m.Tagged,
		Local:         m.Local,
		Unrecoverable: m.Unrecoverable || !m.Tagged,
	}
}

// askPolicyRuleFor returns the primary ask rule for an action.
func askPolicyRuleFor(rules []ApprovalRule, action hitl.ProposedAction, actionLeased, hostCovered bool) (ApprovalRule, string, bool) {
	units := commandUnitsForAction(action)
	if !actionLeased && len(units) > 0 {
		if rule, matched, ok := matchCommandRules(rules, units); ok && rule.Effect == ApprovalEffectAsk {
			return rule, matched, true
		}
	}
	if !actionLeased {
		if _, rule, ok := matchGeneralRules(rules, action); ok && rule.Effect == ApprovalEffectAsk {
			return rule, generalRuleSubject(rule, action), true
		}
	}
	if hostCovered {
		return ApprovalRule{}, "", false
	}
	// Tool and command rules remain the card's primary rule.
	if rule, ok := matchHostResourceRules(rules, action.Resources.HostResources, action.Resources.HostResourceFamilies); ok &&
		rule.Effect == ApprovalEffectAsk {
		return rule, strings.Join(action.Resources.HostResources, ", "), true
	}
	return ApprovalRule{}, "", false
}

// generalRuleSubject is what a rule asks about. A rule that covers the tool
// that ran a stage asks about that tool, so one answer holds for its stages.
func generalRuleSubject(rule ApprovalRule, action hitl.ProposedAction) string {
	if rule.Category == ApprovalCategoryTool {
		return cmp.Or(matchedEntryName(rule.Pattern, action.Invocation), matchedToolName(rule.Pattern, action.Invocation))
	}
	return action.Invocation.Tool
}

func effectiveDenyRulesForLayer(rules []ApprovalRule, action hitl.ProposedAction) []ApprovalRule {
	var matches []ApprovalRule
	units := commandUnitsForAction(action)
	if rule, ok := matchHostResourceRules(rules, action.Resources.HostResources, action.Resources.HostResourceFamilies); ok &&
		rule.Effect == ApprovalEffectDeny {
		matches = append(matches, rule)
	}
	if len(units) > 0 {
		if rule, _, ok := matchCommandRules(rules, units); ok && rule.Effect == ApprovalEffectDeny {
			return append(matches, rule)
		}
	}
	if _, rule, ok := matchGeneralRules(rules, action); ok && rule.Effect == ApprovalEffectDeny {
		matches = append(matches, rule)
	}
	return matches
}

// actionLeaseCovers reports reusable authority for an unchanged boundary.
func (g *RuleApprovalGate) actionLeaseCovers(cfg ApprovalConfig, action hitl.ProposedAction) bool {
	if writeRootGrantCovers(g, cfg.Grants, action) {
		return true
	}
	if grantedPathGrantCovers(g, cfg.Grants, action) {
		return true
	}
	witness := hitl.BoundaryWitness(action.Execution.Contained)
	if g.grants != nil {
		if _, ok := g.grants.matching(action, witness); ok {
			return true
		}
	}
	if _, ok := matchingDurableGrant(cfg.Grants, action, witness); ok {
		return true
	}
	return false
}

// actionExactLeaseCovers reports exact-action authority.
func (g *RuleApprovalGate) actionExactLeaseCovers(cfg ApprovalConfig, action hitl.ProposedAction) bool {
	witness := hitl.BoundaryWitness(action.Execution.Contained)
	if g.grants != nil {
		if grant, ok := g.grants.matching(action, witness); ok && len(grant.ExactActionSet) > 0 {
			return true
		}
	}
	if grant, ok := matchingDurableGrant(cfg.Grants, action, witness); ok && len(grant.ExactActionSet) > 0 {
		return true
	}
	return false
}

// actionPackageLeaseCovers reports package coordinate predicate authority.
// The lease binds coordinates, scope, and expiry only; the registry-only
// execution boundary applies to every run, so the witness is not part of it.
func (g *RuleApprovalGate) actionPackageLeaseCovers(cfg ApprovalConfig, action hitl.ProposedAction) bool {
	if action.Execution.PackageExecution == nil || len(action.Execution.PackageExecution.Packages) == 0 {
		return false
	}
	pattern := hitl.PackageCoordinatePattern(action.Execution.PackageExecution)
	if pattern == "" {
		return false
	}
	if g.grants != nil {
		for _, grant := range g.grants.live(action.Scope.ChatSession()) {
			if grant.Predicate.Category == hitl.ApprovalGrantCategoryPackageCoordinate &&
				grant.Predicate.Pattern == pattern &&
				GrantScopeApplies(grant, action) {
				return true
			}
		}
	}
	for _, grant := range cfg.Grants {
		dGrant := grant.ToDomain()
		if dGrant.Predicate.Category == hitl.ApprovalGrantCategoryPackageCoordinate &&
			dGrant.Predicate.Pattern == pattern &&
			GrantScopeApplies(dGrant, action) {
			return true
		}
	}
	return false
}
