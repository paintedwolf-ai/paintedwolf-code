package settings

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostscope"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/packageexec"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/pkg/api"
)

func (g *RuleApprovalGate) GrantOffers(action hitl.ProposedAction, result *hitl.ApprovalResult) ([]hitl.ApprovalGrantOffer, error) {
	return g.offersNamingRules(action, result, true)
}

// AbsorbedGrantOffers omits the time rung supplied by the capability card.
func (g *RuleApprovalGate) AbsorbedGrantOffers(action hitl.ProposedAction, result *hitl.ApprovalResult) ([]hitl.ApprovalGrantOffer, error) {
	return g.offersNamingRules(action, result, false)
}

// offersNamingRules names the path rules of the card in each offered approval of
// a path, which answers those rules later and no others.
func (g *RuleApprovalGate) offersNamingRules(action hitl.ProposedAction, result *hitl.ApprovalResult, ownsCard bool) ([]hitl.ApprovalGrantOffer, error) {
	offers, err := g.offersForCard(action, result, ownsCard)
	if err != nil || len(offers) == 0 {
		return offers, err
	}
	rules := hitl.PathRuleKeys(result.MatchedRules)
	for i := range offers {
		if len(rules) == 0 || offers[i].Grant.Predicate.Category != hitl.ApprovalGrantCategoryPath {
			continue
		}
		grant := canonicalizePathGrant(offers[i].Grant)
		if grant.Predicate.Path != nil {
			grant.Predicate.Path.Rules = rules
			offers[i].Grant = grant
		}
	}
	return offers, nil
}

func (g *RuleApprovalGate) offersForCard(action hitl.ProposedAction, result *hitl.ApprovalResult, ownsCard bool) ([]hitl.ApprovalGrantOffer, error) {
	if g == nil || g.store == nil || !result.Required() {
		return nil, nil
	}
	reuse := result.Decision.Reuse()
	if !reuse.Offered() {
		return nil, nil
	}
	// Secret release uses exact fingerprint authority.
	for _, fired := range result.Decision.Gates() {
		if fired == api.GateSecretOutbound {
			return nil, nil
		}
	}
	group := ""
	if !ownsCard {
		group = hitl.GroupAlsoAllow
	}
	ruled := slices.ContainsFunc(result.MatchedRules, func(rule hitl.ApprovalRuleMatch) bool {
		return rule.Category == string(ApprovalCategoryPath)
	})
	if ruled {
		action = withRuledFiles(g.policyFor(context.Background(), action).layers, action)
	}
	if executionCapabilityDecision(result) {
		return g.executionCapabilityOffers(action, result, ownsCard, group), nil
	}
	if action.Execution.PackageExecution != nil && (slices.Contains(result.Decision.Gates(), api.GateRemotePackageExecution) || slices.Contains(result.Decision.Gates(), api.GateRemotePackageExecutionKnown)) {
		offers := withinReuse(g.packageCoordinateOffers(action, reuse, ownsCard, group), reuse)
		return append(offers, g.hostResourceGroupOffers(action, false)...), nil
	}
	predicate := GrantPredicateForAction(action)
	if row := action.Invocation.Row; row != nil {
		predicate.Pattern = rowAnswerSubject(action.Invocation, result.MatchedRules)
	}
	if action.Invocation.Tool == "write_root" && predicate.Pattern != "" {
		offers := withinReuse(g.writeRootOffers(action, predicate.Pattern, ownsCard, reuse, group), reuse)
		return append(offers, g.hostResourceGroupOffers(action, false)...), nil
	}
	// Exact-action reuse takes precedence over family ladders.
	if reuse.Shape == gate.ReuseExactAction {
		offers := withinReuse(exactActionGrantOffers(action, reuse, ownsCard, group), reuse)
		return append(offers, g.hostResourceGroupOffers(action, false)...), nil
	}
	if slices.Contains(result.Decision.Gates(), api.GateAgentPolicyChange) {
		predicate := agentPolicyPredicate(action, result.Decision.Posture)
		offers := withinReuse(g.grantOffersForPredicate(action, predicate, ownsCard, reuse, group), reuse)
		return append(offers, g.hostResourceGroupOffers(action, false)...), nil
	}
	if action.Invocation.Tool == hitl.NetworkEgressTool && opaqueEgressAction(action.Invocation.Args) && predicate.Pattern != "" {
		offers := withinReuse(g.opaqueEgressOffers(action, predicate, ownsCard, reuse, group), reuse)
		return append(offers, g.hostResourceGroupOffers(action, false)...), nil
	}
	if gate.IsFilesystem(result.Decision.Primary) {
		target := result.Decision.File
		if target == nil {
			return g.hostResourceGroupOffers(action, false), nil
		}
		offers, err := GrantedPathOffers(action, *target, result.Decision, g.sources.Locations)
		if err != nil {
			return nil, err
		}
		return append(offers, g.hostResourceGroupOffers(action, false)...), nil
	}
	matchedHostResource := false
	matchedOrdinaryRule := false
	for _, matched := range result.MatchedRules {
		if matched.Category == string(ApprovalCategoryHostResource) {
			matchedHostResource = true
			continue
		}
		matchedOrdinaryRule = true
	}
	hostResourcePrimary := matchedHostResource && !matchedOrdinaryRule
	if hostResourcePrimary {
		predicate = hostResourceGrantPredicate(action)
	}
	// Approving a tool or a command as such would not answer a path rule.
	exact := predicate.Category == ApprovalCategoryCommand || predicate.Pattern == ""
	if ownsCard && exact || ruled && !exact && predicate.Category != ApprovalCategoryPath {
		offers := withinReuse(exactActionGrantOffers(action, reuse, ownsCard, group), reuse)
		return append(offers, g.hostResourceGroupOffers(action, hostResourcePrimary)...), nil
	}
	offers := withinReuse(g.grantOffersForPredicate(action, predicate, ownsCard, reuse, group), reuse)
	return append(offers, g.hostResourceGroupOffers(action, hostResourcePrimary)...), nil
}

// hostResourceGroupOffers is the Host resources ladder. Reuse is predicate ×
// device, independent of the primary gate's ceiling.
func (g *RuleApprovalGate) hostResourceGroupOffers(
	action hitl.ProposedAction, hostResourcePrimary bool,
) []hitl.ApprovalGrantOffer {
	if hostResourcePrimary || len(action.Resources.HostResources) == 0 {
		return nil
	}
	hrReuse := gate.HostResourceReuse()
	hr := g.grantOffersForPredicate(action, hostResourceGrantPredicate(action), false, hrReuse, hitl.GroupHostResources)
	return withinReuse(hr, hrReuse)
}

// grantOffersForPredicate retains the durable slot even when its authority is unavailable.
func (g *RuleApprovalGate) grantOffersForPredicate(action hitl.ProposedAction, predicate ApprovalRule, mintsTimeRung bool, reuse gate.Reuse, group string) []hitl.ApprovalGrantOffer {
	if predicate.Category == ApprovalCategoryCommand || predicate.Pattern == "" {
		return nil
	}
	witness := hitl.BoundaryWitness(action.Execution.Contained)
	offers := make([]hitl.ApprovalGrantOffer, 0, 3)
	if mintsTimeRung {
		day := hitl.DayRung(g.makeGrantOffer(action, predicate, dayCarrierScope(reuse, action), witness, group))
		day.Group = group
		offers = append(offers, day)
	}
	offers = append(offers, g.makeGrantOffer(action, predicate, hitl.ApprovalGrantScopeChat, witness, group))
	durable := g.makeGrantOffer(action, predicate, durableSlotScope(predicate.Category, reuse), witness, group)
	return append(offers, durableSlotOffer(durable, action, reuse))
}

// durableSlotScope is the widest scope a predicate may carry: device for the
// machine-level subjects, project otherwise. The slot title follows the scope.
func durableSlotScope(cat ApprovalCategory, reuse gate.Reuse) hitl.ApprovalGrantScope {
	if scopeWithin(hitl.ApprovalGrantScopeDevice, reuse.Scope) && deviceRungCategory(cat) {
		return hitl.ApprovalGrantScopeDevice
	}
	return hitl.ApprovalGrantScopeProject
}

// durableSlotOffer keeps unavailable authority visible with its disabling reason.
func durableSlotOffer(durable hitl.ApprovalGrantOffer, action hitl.ProposedAction, reuse gate.Reuse) hitl.ApprovalGrantOffer {
	switch {
	case !action.Scope.HasProjectIdentity():
		return hitl.DisabledOffer(durable, hitl.NoteNoProjectOpen)
	case !scopeWithin(durable.Scope, reuse.Scope):
		return hitl.DisabledOffer(durable, hitl.NoteEndsWithChat)
	}
	return durable
}

// opaqueEgressOffers combines exact time grants with a port-bound site grant.
func (g *RuleApprovalGate) opaqueEgressOffers(action hitl.ProposedAction, family ApprovalRule, mintsTimeRung bool, reuse gate.Reuse, group string) []hitl.ApprovalGrantOffer {
	exact := gate.Reuse{Shape: reuse.Shape, Scope: gate.ScopeChat, DayCarrier: reuse.DayCarrier}
	offers := exactActionTimeRungs(action, exact, mintsTimeRung)
	witness := hitl.BoundaryWitness(action.Execution.Contained)
	durable := g.makeGrantOffer(action, family, hitl.ApprovalGrantScopeProject, witness, group)
	durable.ReaskWhen = hitl.ReaskWhenDifferentSiteOrPort
	durable.Grant.ReaskWhen = durable.ReaskWhen
	return groupOffers(append(offers, durableSlotOffer(durable, action, reuse)), group)
}

// deviceRungCategory reports whether a predicate subject may carry the 30-day
// rung. Tool is excluded: a month of a whole tool is too wide to offer.
func deviceRungCategory(cat ApprovalCategory) bool {
	spec, ok := hitl.ApprovalGrantCategorySpecFor(hitl.ApprovalGrantCategory(cat))
	return ok && spec.DeviceRungAllowed
}

// dayCarrierScope returns the scope carried by the one-day option.
func dayCarrierScope(reuse gate.Reuse, action hitl.ProposedAction) hitl.ApprovalGrantScope {
	if reuse.DayScope() == gate.ScopeChat || !action.Scope.HasProjectIdentity() {
		return hitl.ApprovalGrantScopeChat
	}
	return hitl.ApprovalGrantScopeProject
}

// exactActionGrantOffers builds the ladder for byte-identical actions: day,
// chat, and the project slot — disabled in place when it cannot be picked.
func exactActionGrantOffers(action hitl.ProposedAction, reuse gate.Reuse, mintsTimeRung bool, group string) []hitl.ApprovalGrantOffer {
	offers := exactActionTimeRungs(action, reuse, mintsTimeRung)
	offers = append(offers, durableSlotOffer(hitl.ExactActionOfferAtScope(action, hitl.ApprovalGrantScopeProject), action, reuse))
	return groupOffers(offers, group)
}

// exactActionTimeRungs is the top of every exact-action ladder: the day rung
// when this card mints it, then the chat rung.
func exactActionTimeRungs(action hitl.ProposedAction, reuse gate.Reuse, mintsTimeRung bool) []hitl.ApprovalGrantOffer {
	offers := make([]hitl.ApprovalGrantOffer, 0, 3)
	if mintsTimeRung {
		offers = append(offers, hitl.DayRung(hitl.ExactActionOfferAtScope(action, dayCarrierScope(reuse, action))))
	}
	return append(offers, hitl.ExactActionOffer(action))
}

func groupOffers(offers []hitl.ApprovalGrantOffer, group string) []hitl.ApprovalGrantOffer {
	if group != "" {
		for i := range offers {
			offers[i].Group = group
		}
	}
	return offers
}

func (g *RuleApprovalGate) makeGrantOffer(action hitl.ProposedAction, rule ApprovalRule, scope hitl.ApprovalGrantScope, witness hitl.ApprovalGrantWitness, group string) hitl.ApprovalGrantOffer {
	now := time.Now().UTC()
	coverage := coverageForRule(rule)
	if rule.Category == ApprovalCategoryTool && action.Invocation.Row.StandsFor(rule.Pattern) {
		coverage = "“" + strings.Join(recordrelations.ActsOf(rule.Pattern), "”, “") + "”"
	}
	idChat, idProject, idWitness, reaskWhen := bindPredicateOfferIdentity(action, rule, scope, witness)
	predicate := hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategory(rule.Category), Pattern: rule.Pattern}
	if rule.Category == ApprovalCategoryHost {
		hostSubj := hitl.HostSubjectFromPattern(rule.Pattern)
		if hostSubj.Valid() {
			predicate.Host = &hostSubj
		}
	}
	grant := hitl.ApprovalGrant{
		Scope:         scope,
		Predicate:     predicate,
		ChatSessionID: action.Scope.ChatSession(),
		ProjectID:     action.Scope.ProjectID,
		ProjectDir:    action.Scope.ProjectDir,
		Coverage:      coverage,
		GrantedAt:     now,
		Witness:       idWitness,
		ReaskWhen:     reaskWhen,
	}
	var rung hitl.ApprovalOptionRung
	switch scope {
	case hitl.ApprovalGrantScopeOnce:
		// Single-use permits are minted per call, never offered as a lease.
	case hitl.ApprovalGrantScopeChat:
		rung = hitl.ApprovalRungChat
		grant.Title = hitl.TitleAllowForThisChat
		grant.ExpiresWhen = hitl.ExpiresWhenChatDeleted
	case hitl.ApprovalGrantScopeProject:
		rung = hitl.ApprovalRungProject
		expires := now.Add(hitl.ProjectLeaseDuration)
		grant.Title = hitl.TitleAllowForThisProject
		grant.ExpiresAt = &expires
		grant.ExpiresWhen = hitl.ExpiresIn7DaysOrRevoked
	case hitl.ApprovalGrantScopeDevice:
		rung = hitl.ApprovalRungDevice
		expires := now.Add(hitl.DeviceLeaseDuration)
		grant.Title = hitl.TitleAllowOnThisDevice
		grant.ExpiresAt = &expires
		grant.ExpiresWhen = hitl.ExpiresIn30DaysOrRevoked
		if deviceSpatialCategory(rule.Category) {
			grant.ChatSessionID = ""
		} else {
			grant.Coverage = coverage + hitl.DeviceCoverageSuffix
			coverage = grant.Coverage
		}
	}
	grant.ID = hitl.ApprovalGrantID(scope, hitl.ApprovalGrantCategory(rule.Category), rule.Pattern, idChat, idProject, idWitness, nil)
	return hitl.ApprovalGrantOffer{
		ID: grant.ID, Rung: rung, Scope: scope, Group: group, Title: grant.Title, Coverage: coverage,
		ExpiresWhen: grant.ExpiresWhen, ReaskWhen: grant.ReaskWhen, Subject: gate.ReusePredicate, Grant: grant,
	}
}

// deviceSpatialCategory is a machine-local subject: device scope matches the
// named catalog ids on any project.
func deviceSpatialCategory(cat ApprovalCategory) bool {
	return cat == ApprovalCategoryHostResource
}

func (g *RuleApprovalGate) writeRootOffers(action hitl.ProposedAction, rawRoot string, mintsTimeRung bool, reuse gate.Reuse, group string) []hitl.ApprovalGrantOffer {
	root := pathgrant.Canonical(rawRoot)
	if root == "" {
		if strings.TrimSpace(rawRoot) != "" {
			root = rawRoot
		}
	}
	if root == "" {
		return nil
	}
	subject := gate.ReusePredicate
	if reuse.Shape == gate.ReuseExactAction {
		subject = gate.ReuseExactAction
	}
	witness := hitl.BoundaryWitness(action.Execution.Contained)
	makeOffer := func(scope hitl.ApprovalGrantScope) hitl.ApprovalGrantOffer {
		now := time.Now().UTC()
		idChat, idProject, idWitness := action.Scope.ChatSession(), action.Scope.ProjectID, witness
		reaskWhen := "the destination, project, tool definition, or confinement changes"
		if scope == hitl.ApprovalGrantScopeDevice {
			idWitness = hitl.ApprovalGrantWitness{}
			idChat, idProject = "", ""
			reaskWhen = "a different write root is named"
		}
		pathPred := &pathgrant.Path{Path: root, Access: pathgrant.AccessWrite, Tree: true}
		coverage := "writes within `" + root + "`"
		approvedPath := ""
		if strings.TrimSpace(rawRoot) != "" && rawRoot != root {
			approvedPath = rawRoot
		}
		grant := hitl.ApprovalGrant{
			Scope:         scope,
			Predicate:     hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: root, Path: pathPred},
			ChatSessionID: action.Scope.ChatSession(),
			ProjectID:     action.Scope.ProjectID,
			ProjectDir:    action.Scope.ProjectDir,
			Coverage:      coverage,
			GrantedAt:     now,
			Witness:       idWitness,
			ReaskWhen:     reaskWhen,
			ApprovedPath:  approvedPath,
		}
		var rung hitl.ApprovalOptionRung
		switch scope {
		case hitl.ApprovalGrantScopeOnce:
			// Single-use permits are minted per call, never offered as a lease.
		case hitl.ApprovalGrantScopeChat:
			rung = hitl.ApprovalRungChat
			grant.Title = hitl.TitleAllowForThisChat
			grant.ExpiresWhen = hitl.ExpiresWhenChatDeleted
		case hitl.ApprovalGrantScopeProject:
			rung = hitl.ApprovalRungProject
			expires := now.Add(hitl.ProjectLeaseDuration)
			grant.Title = hitl.TitleAllowForThisProject
			grant.ExpiresAt = &expires
			grant.ExpiresWhen = hitl.ExpiresIn7DaysOrRevoked
		case hitl.ApprovalGrantScopeDevice:
			rung = hitl.ApprovalRungDevice
			expires := now.Add(hitl.DeviceLeaseDuration)
			grant.Title = hitl.TitleAllowOnThisDevice
			grant.ExpiresAt = &expires
			grant.ExpiresWhen = hitl.ExpiresIn30DaysOrRevoked
			grant.ChatSessionID = ""
		}
		grant.ID = hitl.ApprovalGrantID(scope, hitl.ApprovalGrantCategoryPath, root, idChat, idProject, idWitness, nil)
		return hitl.ApprovalGrantOffer{
			ID: grant.ID, Rung: rung, Scope: scope, Group: group, Title: grant.Title, Coverage: coverage,
			ExpiresWhen: grant.ExpiresWhen, ReaskWhen: grant.ReaskWhen, Subject: subject, Grant: grant,
		}
	}
	offers := make([]hitl.ApprovalGrantOffer, 0, 3)
	if mintsTimeRung {
		day := hitl.DayRung(makeOffer(dayCarrierScope(reuse, action)))
		day.Group = group
		offers = append(offers, day)
	}
	offers = append(offers, makeOffer(hitl.ApprovalGrantScopeChat))
	durable := makeOffer(durableSlotScope(ApprovalCategoryPath, reuse))
	return append(offers, durableSlotOffer(durable, action, reuse))
}

// bindPredicateOfferIdentity sets grant-id bindings for one predicate offer.
func bindPredicateOfferIdentity(
	action hitl.ProposedAction, rule ApprovalRule, scope hitl.ApprovalGrantScope, witness hitl.ApprovalGrantWitness,
) (idChat, idProject string, idWitness hitl.ApprovalGrantWitness, reaskWhen string) {
	idChat, idProject, idWitness = action.Scope.ChatSession(), action.Scope.ProjectID, witness
	reaskWhen = "the destination, project, tool definition, or confinement changes"
	switch rule.Category {
	case ApprovalCategory(hitl.ApprovalGrantCategoryExecutionCapability):
		idWitness = hitl.ApprovalGrantWitness{UnheldPathRules: witness.UnheldPathRules}
		reaskWhen = "the permission expires or is revoked, the chat is deleted, or a different capability is requested"
		if rule.Pattern == string(hitl.ExecutionCapabilityHostExecution) {
			reaskWhen += ", or a path rule that this card does not name denies something"
		}
	case ApprovalCategoryHostResource:
		idWitness = hitl.ApprovalGrantWitness{}
		switch scope {
		case hitl.ApprovalGrantScopeDevice:
			idChat, idProject = "", ""
			reaskWhen = "a different host resource is named"
		case hitl.ApprovalGrantScopeProject:
			idChat = ""
			reaskWhen = "a different host resource is named or the project changes"
		default:
			reaskWhen = "a different host resource is named or the chat is deleted"
		}
	case ApprovalCategoryAgentPolicy:
		idWitness = hitl.ApprovalGrantWitness{}
		reaskWhen = "a change reaches agent-policy files outside this approval or the chat is deleted"
	case ApprovalCategoryTool, ApprovalCategoryCommand, ApprovalCategoryMCP, ApprovalCategoryPath,
		ApprovalCategoryHost, ApprovalCategorySocketPath, ApprovalCategorySecret, ApprovalCategorySecretRedact,
		ApprovalCategoryActionSet, ApprovalCategoryPackageCoordinate, ApprovalCategoryLocalPort,
		legacyCategoryWriteRoot:
	}
	return idChat, idProject, idWitness, reaskWhen
}

func coverageForRule(rule ApprovalRule) string {
	switch rule.Category {
	case ApprovalCategory(hitl.ApprovalGrantCategoryExecutionCapability):
		return hitl.ExecutionCapabilityCoverage(rule.Pattern)
	case ApprovalCategoryHost:
		return hostscope.Coverage(rule.Pattern)
	case ApprovalCategoryPath, legacyCategoryWriteRoot:
		return "operations on the exact path `" + rule.Pattern + "`"
	case ApprovalCategoryMCP:
		return "the `" + rule.Pattern + "` MCP action"
	case ApprovalCategoryAgentPolicy:
		return agentPolicyCoverage(rule.Pattern)
	case ApprovalCategoryHostResource:
		return "use of host resources `" + strings.ReplaceAll(rule.Pattern, ",", "`, `") + "`"
	case ApprovalCategoryTool:
		if approval, ok := recordrelations.ApprovalOf(rule.Pattern); ok {
			return "“" + approval.Title + "”"
		}
		return "the `" + rule.Pattern + "` tool"
	case ApprovalCategoryCommand, ApprovalCategorySocketPath,
		ApprovalCategorySecret, ApprovalCategorySecretRedact, ApprovalCategoryActionSet,
		ApprovalCategoryPackageCoordinate, ApprovalCategoryLocalPort:
		return ""
	default:
		return ""
	}
}

func (g *RuleApprovalGate) ApplyGrant(grant hitl.ApprovalGrant) (bool, error) {
	if err := hitl.ValidateElevatedEffects(grant.ElevatedEffects); err != nil {
		return false, err
	}
	var (
		spec    hitl.ApprovalGrantCategorySpec
		hasSpec bool
	)
	if grant.Predicate.Category != "" {
		spec, hasSpec = hitl.ApprovalGrantCategorySpecFor(grant.Predicate.Category)
		if !hasSpec {
			return false, fmt.Errorf("unknown approval category %q", grant.Predicate.Category)
		}
	}
	if grant.Predicate.Category == hitl.ApprovalGrantCategoryExecutionCapability {
		if err := validateExecutionCapabilityGrant(grant); err != nil {
			return false, err
		}
	}
	if grant.Predicate.Category == hitl.ApprovalGrantCategorySecret {
		if err := hitl.ValidateSecretRelease(grant); err != nil {
			return false, err
		}
	}
	if grant.Predicate.Category == hitl.ApprovalGrantCategoryLocalPort {
		if grant.Predicate.LocalPort == nil || !grant.Predicate.LocalPort.Valid() {
			return false, fmt.Errorf("local_port grant requires a valid local_port predicate")
		}
	}
	if grant.Predicate.Category == hitl.ApprovalGrantCategorySocketPath || grant.Predicate.Category == hitl.ApprovalGrantCategorySocketCapability {
		for _, target := range grant.SocketTargets() {
			if err := target.Binding.ValidateShape(); err != nil {
				return false, err
			}
			if !grant.Unavailable && grant.Scope != hitl.ApprovalGrantScopeOnce {
				if err := confine.RevalidateSocketGrant(confine.SocketGrant{
					ApprovedPath: target.ApprovedPath, ResolvedPath: target.ResolvedPath, Binding: target.Binding,
				}); err != nil {
					return false, err
				}
			}
		}
	}
	if hasSpec && spec.StoredInExternalRuntime &&
		grant.Scope != hitl.ApprovalGrantScopeChat && grant.Scope != hitl.ApprovalGrantScopeOnce {
		// External-runtime boundary leases never reach the durable approvals.yaml store.
		return false, nil
	}
	if grant.Predicate.Category == hitl.ApprovalGrantCategoryDirectIP {
		if grant.Predicate.DirectIP == nil || !grant.Predicate.DirectIP.Valid() {
			return false, fmt.Errorf("direct_ip grant requires a valid direct_ip predicate")
		}
	}
	if grant.Predicate.Category == hitl.ApprovalGrantCategoryControlPlane {
		if grant.Scope != hitl.ApprovalGrantScopeOnce || grant.Predicate.ControlPlane == nil || !grant.Predicate.ControlPlane.Valid() {
			return false, fmt.Errorf("control_plane grant must be a valid once grant")
		}
	}
	if hasSpec && !spec.Reusable &&
		grant.Scope != hitl.ApprovalGrantScopeOnce {
		return false, fmt.Errorf("non-reusable approval category %q cannot acquire %s authority", grant.Predicate.Category, grant.Scope)
	}
	if grant.Predicate.Category == hitl.ApprovalGrantCategoryHost && grant.Predicate.Host == nil && strings.TrimSpace(grant.Predicate.Pattern) != "" {
		hostSubj := hitl.HostSubjectFromPattern(grant.Predicate.Pattern)
		if hostSubj.Valid() {
			grant.Predicate.Host = &hostSubj
		}
	}
	if grant.Scope == hitl.ApprovalGrantScopeOnce {
		return g.grants.putOnce(grant)
	}
	grant = canonicalizePathGrant(grant)
	grant.ExpiresAt = grant.ResolveExpiry(time.Now())
	if grant.Scope == hitl.ApprovalGrantScopeChat {
		return g.grants.put(grant), nil
	}
	if g.store == nil {
		return false, fmt.Errorf("durable approval store is not configured")
	}
	persisted := ApprovalGrant{
		ID: grant.ID, Scope: grant.Scope, Category: ApprovalCategory(grant.Predicate.Category),
		Pattern: grant.Predicate.Pattern, ProjectID: grant.ProjectID, ProjectDir: grant.ProjectDir, Title: grant.Title,
		Coverage: grant.Coverage, GrantedAt: grant.GrantedAt, ExpiresAt: grant.ExpiresAt,
		ExpiresWhen: grant.ExpiresWhen, ReaskWhen: grant.ReaskWhen, Witness: grant.Witness,
		Path:         clonePathPredicate(grant.Predicate.Path),
		LocalPort:    grant.Predicate.LocalPort.Clone(),
		ApprovedPath: grant.ApprovedPath, ResolvedPath: grant.ResolvedPath, Binding: grant.Binding, Unavailable: grant.Unavailable, Source: grant.Source,
		OwnerOperationID:    grant.OwnerOperationID,
		GrantedByPersonID:   grant.GrantedByPersonID,
		GrantedByPolicy:     grant.GrantedByPolicy,
		SecretFingerprints:  append([]string(nil), grant.SecretFingerprints...),
		SecretDestinationID: grant.SecretDestinationID,
		SecretRecipients:    append([]secretmatch.Recipient(nil), grant.SecretRecipients...),
		SecretNames:         append([]string(nil), grant.SecretNames...),
		ExactActionSet:      append([]string(nil), grant.ExactActionSet...),
		ElevatedEffects:     slices.Clone(grant.ElevatedEffects),
	}
	return g.store.UpsertGlobalGrant(persisted)
}

func canonicalizePathGrant(grant hitl.ApprovalGrant) hitl.ApprovalGrant {
	if grant.Predicate.Path != nil && strings.TrimSpace(grant.Predicate.Path.Path) != "" {
		cp := *grant.Predicate.Path
		raw := cp.Path
		if canonical := pathgrant.Canonical(raw); canonical != "" {
			if strings.TrimSpace(grant.ApprovedPath) == "" && raw != canonical {
				grant.ApprovedPath = raw
			}
			cp.Path = canonical
			grant.Predicate.Pattern = canonical
		}
		grant.Predicate.Path = &cp
		return grant
	}
	if ApprovalCategory(grant.Predicate.Category) == ApprovalCategoryPath {
		raw := grant.Predicate.Pattern
		if canonical := resolveGrantPath(raw, grant.ProjectDir); canonical != "" {
			if strings.TrimSpace(grant.ApprovedPath) == "" && raw != canonical {
				grant.ApprovedPath = raw
			}
			grant.Predicate.Pattern = canonical
			grant.Predicate.Path = &pathgrant.Path{Path: canonical, Access: pathgrant.AccessWrite, Tree: false}
		}
	}
	return grant
}

// PathGrants returns every active path grant visible to session and project,
// combining chat leases from sessionGrants with durable leases from approvals.yaml.
func (g *RuleApprovalGate) PathGrants(session, project string) []pathgrant.Path {
	if g == nil {
		return nil
	}
	session = strings.TrimSpace(session)
	project = strings.TrimSpace(project)
	var out []pathgrant.Path
	if g.grants != nil && session != "" {
		for _, grant := range g.grants.live(session) {
			if grant.Predicate.Category != hitl.ApprovalGrantCategoryPath || grant.Predicate.Path == nil || grant.Predicate.Path.Path == "" {
				continue
			}
			if project != "" && grant.ProjectID != "" && grant.ProjectID != project {
				continue
			}
			out = append(out, *grant.Predicate.Path)
		}
	}
	if g.store != nil {
		for _, grant := range g.store.GlobalGrants() {
			if grant.Category != ApprovalCategoryPath || grant.Path == nil || grant.Path.Path == "" {
				continue
			}
			if grant.ToDomain().AppliesInProject(project) {
				out = append(out, *grant.Path)
			}
		}
	}
	return out
}

// PortGrants returns every active local_port grant visible to session and project,
// combining chat leases from sessionGrants with durable leases from approvals.yaml.
func (g *RuleApprovalGate) PortGrants(session, project string) []hitl.LocalPort {
	if g == nil {
		return nil
	}
	session = strings.TrimSpace(session)
	project = strings.TrimSpace(project)
	var out []hitl.LocalPort
	if g.grants != nil && session != "" {
		for _, grant := range g.grants.live(session) {
			if grant.Predicate.Category != hitl.ApprovalGrantCategoryLocalPort || grant.Predicate.LocalPort == nil || !grant.Predicate.LocalPort.Valid() {
				continue
			}
			if project != "" && grant.ProjectID != "" && grant.ProjectID != project {
				continue
			}
			out = append(out, *grant.Predicate.LocalPort)
		}
	}
	if g.store != nil {
		for _, grant := range g.store.GlobalGrants() {
			if grant.Category != ApprovalCategoryLocalPort || grant.LocalPort == nil || !grant.LocalPort.Valid() {
				continue
			}
			if grant.ToDomain().AppliesInProject(project) {
				out = append(out, *grant.LocalPort)
			}
		}
	}
	return out
}

// approvalScopeRef resolves the settings layer an action is evaluated against.
// An action carrying either project identity reads the project layer.
func approvalScopeRef(action hitl.ProposedAction) (llm.SettingsScope, ProjectRef) {
	return ScopeForProjectRef(projectRef(action.Scope))
}

// effectiveConfig is the merged device-and-project approval policy for one action.
func (g *RuleApprovalGate) effectiveConfig(action hitl.ProposedAction) ApprovalConfig {
	if g == nil || g.store == nil {
		return ApprovalConfig{}
	}
	return g.store.EffectiveConfig(projectRef(action.Scope))
}

func (g *RuleApprovalGate) GrantCovers(action hitl.ProposedAction) bool {
	if g == nil || g.store == nil {
		return false
	}
	return g.actionLeaseCovers(g.effectiveConfig(action), action)
}

func (g *RuleApprovalGate) HostResourceLeaseCovers(action hitl.ProposedAction) bool {
	if g == nil || g.store == nil || len(action.Resources.HostResources) == 0 {
		return false
	}
	return hostResourceGrantCovers(g, g.effectiveConfig(action).Grants, action)
}

func (g *RuleApprovalGate) RevokeGrant(id string) (bool, error) {
	revokedOnce := g.grants != nil && g.grants.revokeOnceByID(id, "")
	if g.grants != nil && g.grants.revoke(id) {
		return true, nil
	}
	if g.store == nil {
		return revokedOnce, nil
	}
	revokedDurable, err := g.store.RevokeGlobalGrant(id)
	return revokedOnce || revokedDurable, err
}

func (g *RuleApprovalGate) RevokeGrantInstalledBy(id, operationID string) (bool, error) {
	revokedOnce := g.grants != nil && g.grants.revokeOnceByID(id, operationID)
	if g.grants != nil && g.grants.revokeInstalledBy(id, operationID) {
		return true, nil
	}
	if g.store == nil {
		return revokedOnce, nil
	}
	revokedDurable, err := g.store.RevokeGlobalGrantInstalledBy(id, operationID)
	return revokedOnce || revokedDurable, err
}

// ListGrants returns chat and durable leases visible to a chat.
func (g *RuleApprovalGate) ListGrants(chatSessionID string) []hitl.ApprovalGrant {
	var out []hitl.ApprovalGrant
	if g.grants != nil {
		if chatSessionID == "" {
			out = g.grants.liveAll()
		} else {
			out = g.grants.live(chatSessionID)
		}
	}
	if g.store != nil {
		for _, grant := range g.store.GlobalGrants() {
			out = append(out, grant.ToDomain())
		}
	}
	return out
}

// FindGrantByID locates an active chat or durable grant by id.
func (g *RuleApprovalGate) FindGrantByID(id string) (hitl.ApprovalGrant, bool) {
	if g == nil || strings.TrimSpace(id) == "" {
		return hitl.ApprovalGrant{}, false
	}
	if g.grants != nil {
		if grant, ok := g.grants.findByID(id); ok {
			return grant, true
		}
	}
	if g.store != nil {
		for _, grant := range g.store.GlobalGrants() {
			if grant.ID == id {
				return grant.ToDomain(), true
			}
		}
	}
	return hitl.ApprovalGrant{}, false
}

func (g *RuleApprovalGate) RestoreUnavailableSocketGrant(grant hitl.ApprovalGrant) bool {
	if g == nil || g.grants == nil {
		return false
	}
	return g.grants.restoreUnavailableSocketGrant(grant)
}

func (g *RuleApprovalGate) RetireSocketGrant(chatSessionID, grantID, bindingKey string) {
	if g == nil || g.grants == nil {
		return
	}
	g.grants.retireSocketGrant(chatSessionID, grantID, bindingKey)
}

func (g *RuleApprovalGate) HasOnceGrant(key string) bool {
	if g == nil || g.grants == nil {
		return false
	}
	return g.grants.hasOnce(key)
}

func (g *RuleApprovalGate) ConsumeOnceGrant(key string, check func(hitl.ApprovalGrant) error) (hitl.ApprovalGrant, bool, error) {
	if g == nil || g.grants == nil {
		return hitl.ApprovalGrant{}, false, nil
	}
	return g.grants.consumeOnce(key, check)
}

func (g *RuleApprovalGate) ControlPlanePermit(identity confine.ControlPlaneInvocation, binding confine.ControlPlaneAccessBinding, actionDigest string) *confine.ControlPlanePermit {
	if g == nil || g.grants == nil {
		return nil
	}
	return g.grants.controlPlanePermit(identity, binding, actionDigest)
}

func (g *RuleApprovalGate) ReleaseRun(chatSessionID string) {
	if g == nil || g.grants == nil {
		return
	}
	g.grants.releaseOnce(chatSessionID, "")
}

func (g *RuleApprovalGate) ReleaseOnceCategory(chatSessionID string, category hitl.ApprovalGrantCategory) {
	if g == nil || g.grants == nil {
		return
	}
	g.grants.releaseOnce(chatSessionID, category)
}

func (g *RuleApprovalGate) Close() {
	if g == nil || g.grants == nil {
		return
	}
	g.grants.close()
}

var _ hitl.CapabilityGrantStore = (*RuleApprovalGate)(nil)

func (grant ApprovalGrant) ToDomain() hitl.ApprovalGrant {
	predicate := hitl.ApprovalGrantPredicate{
		Category:  hitl.ApprovalGrantCategory(grant.Category),
		Pattern:   grant.Pattern,
		Path:      clonePathPredicate(grant.Path),
		LocalPort: grant.LocalPort.Clone(),
	}
	if grant.Category == ApprovalCategoryHost && strings.TrimSpace(grant.Pattern) != "" {
		hs := hitl.HostSubjectFromPattern(grant.Pattern)
		if hs.Valid() {
			predicate.Host = &hs
		}
	}
	if grant.Category == ApprovalCategorySocketPath && strings.TrimSpace(grant.ApprovedPath) != "" && strings.TrimSpace(grant.ResolvedPath) != "" {
		predicate.Socket = &hitl.SocketSubject{Targets: []hitl.ApprovalSocketTarget{{
			ApprovedPath: strings.TrimSpace(grant.ApprovedPath),
			ResolvedPath: strings.TrimSpace(grant.ResolvedPath),
			Binding:      grant.Binding,
		}}}
	}
	return hitl.ApprovalGrant{
		ID: grant.ID, Scope: grant.Scope,
		Predicate: predicate,
		ProjectID: grant.ProjectID, ProjectDir: grant.ProjectDir, Title: grant.Title, Coverage: grant.Coverage,
		GrantedAt: grant.GrantedAt, ExpiresAt: grant.ExpiresAt, ExpiresWhen: grant.ExpiresWhen,
		ReaskWhen: grant.ReaskWhen, Witness: grant.Witness,
		ApprovedPath: grant.ApprovedPath, ResolvedPath: grant.ResolvedPath, Binding: grant.Binding, Unavailable: grant.Unavailable, Source: grant.Source,
		OwnerOperationID:    grant.OwnerOperationID,
		GrantedByPersonID:   grant.GrantedByPersonID,
		GrantedByPolicy:     grant.GrantedByPolicy,
		SecretFingerprints:  append([]string(nil), grant.SecretFingerprints...),
		SecretDestinationID: grant.SecretDestinationID,
		SecretRecipients:    append([]secretmatch.Recipient(nil), grant.SecretRecipients...),
		SecretNames:         append([]string(nil), grant.SecretNames...),
		ExactActionSet:      append([]string(nil), grant.ExactActionSet...),
		ElevatedEffects:     slices.Clone(grant.ElevatedEffects),
	}
}

func matchingDurableGrant(grants []ApprovalGrant, action hitl.ProposedAction, witness hitl.ApprovalGrantWitness) (ApprovalGrant, bool) {
	for _, grant := range grants {
		if durableWitnessMatches(grant, witness) && grantMatchesAction(grant.ToDomain(), action) {
			return grant, true
		}
	}
	return ApprovalGrant{}, false
}

func durableWitnessMatches(grant ApprovalGrant, witness hitl.ApprovalGrantWitness) bool {
	if grant.Witness.Covers(witness) {
		return true
	}
	// Durable grants minted without an active sandbox (from Settings or
	// project-less device scope) have no project roots to bind; they still
	// require the same filesystem jail and egress confinement, while
	// AppliesInProject enforces project scope.
	withoutRoots := strings.TrimSpace(grant.Source) == "settings" ||
		(grant.Scope == hitl.ApprovalGrantScopeDevice && strings.TrimSpace(grant.ProjectID) == "")
	return withoutRoots &&
		grant.Witness.RootsDigest == "" &&
		grant.Witness.FSJailed == witness.FSJailed &&
		grant.Witness.Egress == witness.Egress &&
		grant.Witness.NamesRules(witness.UnheldPathRules)
}

// withinReuse applies the decision's subject and scope ceilings.
func withinReuse(offers []hitl.ApprovalGrantOffer, reuse gate.Reuse) []hitl.ApprovalGrantOffer {
	if !reuse.Offered() {
		return nil
	}
	out := make([]hitl.ApprovalGrantOffer, 0, len(offers))
	for _, offer := range offers {
		// A disabled slot already states why it is out of reach.
		if offer.Disabled {
			out = append(out, offer)
			continue
		}
		// Time-boxed offers use the day carrier ceiling.
		ceiling := reuse.Scope
		if offer.TTLSeconds > 0 {
			ceiling = reuse.DayScope()
		}
		if shapeWithin(offer.Subject, reuse.Shape) && scopeWithin(offer.Scope, ceiling) {
			out = append(out, offer)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func shapeWithin(offer, ceiling gate.ReuseShape) bool {
	rank := map[gate.ReuseShape]int{
		gate.ReuseExactAction: 1, gate.ReusePredicate: 2,
	}
	return rank[offer] > 0 && rank[offer] <= rank[ceiling]
}

func scopeWithin(scope hitl.ApprovalGrantScope, ceiling gate.Scope) bool {
	rank := map[hitl.ApprovalGrantScope]int{
		hitl.ApprovalGrantScopeChat: 1, hitl.ApprovalGrantScopeProject: 2, hitl.ApprovalGrantScopeDevice: 3,
	}
	ceilingRank := map[gate.Scope]int{gate.ScopeChat: 1, gate.ScopeProject: 2, gate.ScopeDevice: 3}
	return rank[scope] <= ceilingRank[ceiling]
}

func (g *RuleApprovalGate) packageCoordinateOffers(action hitl.ProposedAction, reuse gate.Reuse, mintsTimeRung bool, group string) []hitl.ApprovalGrantOffer {
	if action.Execution.PackageExecution == nil || len(action.Execution.PackageExecution.Packages) == 0 {
		return nil
	}
	pattern := hitl.PackageCoordinatePattern(action.Execution.PackageExecution)
	if pattern == "" {
		return nil
	}
	rule := ApprovalRule{
		Category: ApprovalCategory(hitl.ApprovalGrantCategoryPackageCoordinate),
		Pattern:  pattern,
	}
	offers := g.grantOffersForPredicate(action, rule, mintsTimeRung, reuse, group)
	pkgSummary := packageNamesSummary(action.Execution.PackageExecution)
	coverage := "execution of package " + pkgSummary + " for this project"
	reaskWhen := "a different package version is requested or revoked"
	for i := range offers {
		offers[i].Coverage = coverage
		offers[i].ReaskWhen = reaskWhen
		offers[i].Grant.Coverage = coverage
		offers[i].Grant.ReaskWhen = reaskWhen
	}
	return offers
}

func packageNamesSummary(exec *packageexec.Execution) string {
	if exec == nil || len(exec.Packages) == 0 {
		return "code"
	}
	names := make([]string, 0, len(exec.Packages))
	for _, pkg := range exec.Packages {
		name := strings.TrimSpace(pkg.Name)
		version := strings.TrimSpace(pkg.ResolvedVersion)
		if version == "" {
			version = strings.TrimSpace(pkg.RequestedVersion)
		}
		if version != "" {
			name += "@" + version
		}
		names = append(names, name)
	}
	return strings.Join(names, ", ")
}
