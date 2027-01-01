package gate

import (
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// Verdict reports whether an action proceeds silently or requires review.
type Verdict string

// ExecutionBoundaryFact is the cited fact key naming the execution boundary.
const ExecutionBoundaryFact = FactBoundaryExecution

const (
	// Silent means no live gate fired. The action proceeds and is recorded.
	Silent Verdict = "silent"
	// Ask means at least one live gate fired, or a producer that should have
	// reported did not.
	Ask Verdict = "ask"
)

// Decision combines all approval reasons for one action.
type Decision struct {
	// File pins the crossing the filesystem gate selected for review.
	File    *FileTarget `json:"-"`
	Primary api.ApprovalGate
	Also    []api.ApprovalGate
	// Cited is every input that made this fire. A Decision with none is invalid.
	Cited []Fact
	// ReasonKey groups repeat diagnostics independently of authority.
	ReasonKey string
	// Reasons carries structured gate reasons matching ReasonKey.
	Reasons []Reason
	// Posture is the ask-line this decision was evaluated under. Downstream
	// ladder shaping reads it here so the card and the verdict share one input.
	Posture Posture
}

// ReadsFile reports that a reason to ask names a file the action reads,
// whichever gate or rule gives it.
func (d *Decision) ReadsFile() bool {
	return d != nil && slices.ContainsFunc(d.Cited, func(fact Fact) bool {
		return fact.Key == FactKeyFileMode && fact.Value == string(ModeRead)
	})
}

// Gates returns the primary gate followed by the others that fired.
func (d *Decision) Gates() []api.ApprovalGate {
	if d == nil {
		return nil
	}
	return append([]api.ApprovalGate{d.Primary}, d.Also...)
}

// ReasonSegments returns each gate:reason piece that ReasonKey joins with "|".
// Quiet keys one segment; suppress only when every segment is quieted.
func (d *Decision) ReasonSegments() []string {
	if d == nil || strings.TrimSpace(d.ReasonKey) == "" {
		return nil
	}
	parts := strings.Split(d.ReasonKey, "|")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// Reuse intersects the authority shapes and scopes permitted by every active reason.
func (d *Decision) Reuse() Reuse {
	return reuseCatalog.intersection(d)
}

func (catalog reuseDecls) intersection(d *Decision) Reuse {
	if d == nil {
		return Reuse{}
	}
	out := Reuse{Shape: ReusePredicate, Scope: ScopeDevice, DayCarrier: ScopeDevice}
	narrow := func(r Reuse) bool {
		if !r.Offered() {
			return false
		}
		if shapeRank(r.Shape) < shapeRank(out.Shape) {
			out.Shape = r.Shape
		}
		if scopeRank(r.Scope) < scopeRank(out.Scope) {
			out.Scope = r.Scope
		}
		if scopeRank(r.DayScope()) < scopeRank(out.DayCarrier) {
			out.DayCarrier = r.DayScope()
		}
		return true
	}
	for _, g := range d.Gates() {
		if !narrow(catalog.gates[g].reuse) {
			return Reuse{}
		}
	}
	for _, cited := range d.Cited {
		if entry, ok := catalog.facts[cited.Key]; ok && !narrow(entry.reuse) {
			return Reuse{}
		}
	}
	return out
}

func shapeRank(s ReuseShape) int {
	switch s {
	case "":
		return 0
	case ReuseExactAction:
		return 1
	case ReusePredicate:
		return 2
	default:
		return -1
	}
}

func scopeRank(s Scope) int {
	switch s {
	case "":
		return 0
	case ScopeChat:
		return 1
	case ScopeProject:
		return 2
	case ScopeDevice:
		return 3
	default:
		return -1
	}
}

// definition binds a gate to its stages, required producers, and predicate.
type definition struct {
	gate      api.ApprovalGate
	stages    []Stage
	when      func(Facts) bool
	requires  Producer
	predicate func(Facts) (bool, []Fact, string)
	// reasons names each subject of a gate that several can fire at once.
	reasons          func(Facts) []string
	posturePredicate func(Facts, Posture) (bool, []Fact, string)
	// subjects lists the reasons of a gate that can fire for several at once, so
	// each is answered and quieted on its own.
	subjects func(Facts) []string
}

func definitions() []definition {
	return []definition{
		{
			gate:      api.GateAgentPolicyChange,
			stages:    []Stage{StagePreSpawn},
			when:      func(f Facts) bool { return len(f.AgentPolicyPaths) > 0 },
			requires:  ProducerFilePath,
			predicate: agentPolicyChange,
		},
		{
			gate:             api.GateSecretOutbound,
			stages:           []Stage{StagePreSend},
			when:             ordinaryAction,
			requires:         ProducerPayload,
			posturePredicate: secretOutbound,
		},
		{
			gate:      api.GateConsentDrift,
			stages:    []Stage{StagePreSpawn},
			when:      ordinaryAction,
			requires:  ProducerConsent,
			predicate: consentDrift,
		},
		{
			gate:      api.GateRemotePackageExecution,
			stages:    []Stage{StagePreSpawn},
			when:      func(f Facts) bool { return f.PackageExecution != nil },
			requires:  ProducerPackageExecution | ProducerLease,
			predicate: remotePackageExecution,
		},
		{
			gate:      api.GateRemotePackageExecutionKnown,
			stages:    []Stage{StagePreSpawn},
			when:      func(f Facts) bool { return f.PackageExecution != nil },
			requires:  ProducerPackageExecution | ProducerLease,
			predicate: remotePackageExecutionKnown,
		},
		{
			gate:      api.GateUnobservedChannel,
			stages:    []Stage{StagePreSpawn},
			when:      ordinaryAction,
			requires:  ProducerContainment | ProducerLease,
			predicate: unobservedChannel,
		},
		{
			gate:      api.GateAuthorityMisuse,
			stages:    []Stage{StagePreSpawn, StagePreDial},
			when:      ordinaryAction,
			requires:  ProducerDetection | ProducerContainment,
			predicate: authorityMisuse,
			subjects:  rulesInForce,
		},
		{
			gate:      api.GateSensitiveLocation,
			stages:    []Stage{StagePreSpawn},
			when:      ordinaryAction,
			requires:  ProducerFilePath | ProducerLease,
			predicate: sensitiveLocation,
			subjects:  sensitiveSubjects,
		},
		{
			gate:      api.GateOutsideRootsWrite,
			stages:    []Stage{StagePreSpawn},
			when:      ordinaryAction,
			requires:  ProducerFilePath | ProducerLease,
			predicate: outsideRootsWrite,
			subjects:  outsideFolders(api.GateOutsideRootsWrite),
		},
		{
			gate:      api.GateOutsideRootsRead,
			stages:    []Stage{StagePreSpawn},
			when:      ordinaryAction,
			requires:  ProducerFilePath | ProducerLease,
			predicate: outsideRootsRead,
			subjects:  outsideFolders(api.GateOutsideRootsRead),
		},
		{
			gate:   api.GateSecretExposedOutbound,
			stages: []Stage{StagePreDial},
			when:   ordinaryAction,
			// Requiring the exposure producer means an unwired deployment raises
			// incomplete_facts.
			requires:  ProducerDestination | ProducerExposure | ProducerLease,
			predicate: secretExposedOutbound,
		},
		{
			gate:             api.GateAgentChosenOutbound,
			stages:           []Stage{StagePreDial},
			when:             ordinaryAction,
			requires:         ProducerDestination | ProducerLease,
			posturePredicate: agentChosenOutbound,
		},
		{
			gate:      api.GateFirstHost,
			stages:    []Stage{StagePreDial},
			when:      ordinaryAction,
			requires:  ProducerDestination | ProducerLease,
			predicate: firstHost,
		},
		{
			gate:      api.GateMCPUnleased,
			stages:    []Stage{StagePreSpawn},
			when:      ordinaryAction,
			requires:  ProducerLease,
			predicate: mcpUnleased,
		},
		{
			gate: api.GateUserRule,
			// Destination ask rules are known only once the mediated endpoint exists;
			// deny remains enforcement in the egress broker.
			stages:    []Stage{StagePreSpawn, StagePreDial},
			when:      ordinaryAction,
			requires:  ProducerRule | ProducerLease,
			predicate: userRule,
			reasons:   userRuleReasons,
		},
		{
			gate:      api.GateUnreadCommand,
			stages:    []Stage{StagePreSpawn},
			when:      ordinaryAction,
			requires:  ProducerRule | ProducerLease,
			predicate: unreadCommand,
		},
		{
			gate:      api.GateExplicitApprovalRequest,
			stages:    []Stage{StagePreSpawn},
			when:      func(f Facts) bool { return f.ApprovalRequest != nil && f.CapabilityWidening == nil },
			requires:  ProducerApprovalRequest,
			predicate: explicitApprovalRequest,
		},
		{
			gate:             api.GateCapabilityWidening,
			stages:           []Stage{StagePreSpawn},
			when:             func(f Facts) bool { return f.CapabilityWidening != nil },
			requires:         ProducerApprovalRequest,
			posturePredicate: capabilityWidening,
		},
	}
}

func packageExecutionKnown(execution *PackageExecution) bool {
	if execution == nil || len(execution.Packages) == 0 {
		return false
	}
	for _, pkg := range execution.Packages {
		if pkg.Status != api.PackageIdentityResolved || pkg.AgeDays == nil || *pkg.AgeDays < 7 {
			return false
		}
	}
	return true
}

func packageExecutionFacts(execution *PackageExecution) (bool, []Fact, string) {
	cited := []Fact{
		fact("package.manager", execution.Manager, "package_execution_catalog"),
		fact("package.operation", execution.Operation, "package_execution_catalog"),
		fact("boundary.ambient_secrets", "removed", "confinement"),
		fact(FactBoundaryEgress, "registry-only without another decision", "confinement"),
	}
	for _, pkg := range execution.Packages {
		cited = append(cited, fact("package.system", pkg.System, "registry_identity"))
		coordinate := strings.TrimSpace(pkg.Name)
		if version := strings.TrimSpace(pkg.Version); version != "" {
			coordinate += "@" + version
		}
		cited = append(cited, fact("package.coordinate", coordinate, "registry_identity"))
		if pkg.AgeDays != nil {
			cited = append(cited, fact("package.age_days", strconv.Itoa(*pkg.AgeDays), "registry_identity"))
		}
		cited = append(cited, fact("package.identity_status", string(pkg.Status), "registry_identity"))
		if pkg.SourceRepository != "" {
			cited = append(cited, fact("package.source_repository", pkg.SourceRepository, "registry_identity"))
		}
		if pkg.VerifiedAttestation {
			cited = append(cited, fact("package.attestation", "verified", "registry_identity"))
		}
	}
	return true, cited, execution.Manager + ":" + execution.Operation
}

func remotePackageExecution(f Facts) (bool, []Fact, string) {
	if f.PackageExecution == nil || f.LeasedExact || f.LeasedPackage {
		return false, nil, ""
	}
	if packageExecutionKnown(f.PackageExecution) {
		return false, nil, ""
	}
	return packageExecutionFacts(f.PackageExecution)
}

func remotePackageExecutionKnown(f Facts) (bool, []Fact, string) {
	if f.PackageExecution == nil || f.LeasedExact || f.LeasedPackage {
		return false, nil, ""
	}
	if !packageExecutionKnown(f.PackageExecution) {
		return false, nil, ""
	}
	return packageExecutionFacts(f.PackageExecution)
}

// ordinaryAction is true when this evaluation is not a typed review or a capability widening.
func ordinaryAction(f Facts) bool {
	return f.ApprovalRequest == nil && f.CapabilityWidening == nil
}

func (d definition) appliesAt(s Stage) bool {
	for _, stage := range d.stages {
		if stage == s {
			return true
		}
	}
	return false
}

// Evaluate combines supplied facts. Missing required reports raise GateIncompleteFacts.
func Evaluate(f Facts, p Posture) (Verdict, *Decision) {
	p = p.known()
	var fired []api.ApprovalGate
	citedByGate := make(map[api.ApprovalGate][]Fact)
	reasonsByGate := make(map[api.ApprovalGate][]string)
	var missing []Fact

	for _, d := range definitions() {
		if !d.appliesAt(f.Stage) || !p.Enables(d.gate) {
			continue
		}
		if d.when != nil && !d.when(f) {
			continue
		}
		if !f.Ran.Has(d.requires) {
			missing = append(missing, fact("gate", string(d.gate), "evaluate"))
			continue
		}
		var ok bool
		var facts []Fact
		var reason string
		if d.posturePredicate != nil {
			ok, facts, reason = d.posturePredicate(f, p)
		} else if d.predicate != nil {
			ok, facts, reason = d.predicate(f)
		}
		if !ok {
			continue
		}
		fired = append(fired, d.gate)
		citedByGate[d.gate] = append(citedByGate[d.gate], facts...)
		if d.reasons != nil {
			reasonsByGate[d.gate] = d.reasons(f)
		} else if reason != "" {
			reasonsByGate[d.gate] = []string{reason}
		}
	}

	if len(missing) > 0 {
		missing = append(missing, fact("stage", string(f.Stage), "evaluate"))
		missing = stampFacts(api.GateIncompleteFacts, missing)
		// The reason key is a constant so hitl scopes this gate's quiet to the
		// exact action; a quiet on "the host cannot tell" cannot generalise.
		incompleteReason := Reason{Gate: api.GateIncompleteFacts, Subject: "unreported"}
		return Ask, &Decision{
			Primary:   api.GateIncompleteFacts,
			Cited:     missing,
			ReasonKey: incompleteReason.Segment(),
			Reasons:   []Reason{incompleteReason},
			Posture:   p,
		}
	}
	if len(fired) == 0 {
		return Silent, nil
	}

	sort.SliceStable(fired, func(i, j int) bool { return rank(fired[i]) < rank(fired[j]) })
	cited := make([]Fact, 0)
	var reasons []string
	var structured []Reason
	for _, firedGate := range fired {
		cited = append(cited, stampFacts(firedGate, citedByGate[firedGate])...)
		for _, reason := range reasonsByGate[firedGate] {
			segment := string(firedGate) + ":" + reason
			reasons = append(reasons, segment)
			if parsed, ok := ParseReasonSegment(segment); ok {
				structured = append(structured, parsed)
			}
		}
	}
	return Ask, &Decision{
		File:      reviewedFile(f, fired),
		Primary:   fired[0],
		Also:      fired[1:],
		Cited:     cited,
		ReasonKey: strings.Join(reasons, "|"),
		Reasons:   structured,
		Posture:   p,
	}
}

func stampFacts(gate api.ApprovalGate, facts []Fact) []Fact {
	out := make([]Fact, len(facts))
	copy(out, facts)
	for i := range out {
		out[i].Gate = gate
	}
	return out
}

func agentPolicyChange(f Facts) (bool, []Fact, string) {
	if f.AgentPolicyLeased {
		return false, nil, ""
	}
	cited := make([]Fact, 0, len(f.AgentPolicyPaths))
	for _, path := range f.AgentPolicyPaths {
		cited = append(cited, fact(FactKeyFilePath, path, "agent_policy_target"))
	}
	return len(cited) > 0, cited, "project_agent_policy"
}

func explicitApprovalRequest(f Facts) (bool, []Fact, string) {
	if f.ApprovalRequest == nil || f.ApprovalRequest.Count < 1 {
		return false, nil, ""
	}
	count := strconv.Itoa(f.ApprovalRequest.Count)
	// Reason is a constant; ExactActionQuiet keys the quiet to this action.
	return true, []Fact{fact("actions.count", count, "approval_request")}, "requested"
}

func capabilityWidening(f Facts, p Posture) (bool, []Fact, string) {
	if f.CapabilityWidening == nil || len(f.CapabilityWidening.Axes) == 0 {
		return false, nil, ""
	}
	cw := f.CapabilityWidening
	if p.rule().quietsOwnedLocalServices {
		allSilent := true
		for _, axis := range cw.Axes {
			switch axis {
			case AxisLocalListen:
				// The listener boundary binds loopback only; the port decides.
				if hasPrivilegedPort(cw.Ports) {
					allSilent = false
				}
			case AxisLoopbackConnect:
				if !cw.SelfSpawned {
					allSilent = false
				}
			default:
				allSilent = false
			}
		}
		if allSilent {
			return false, nil, ""
		}
	}
	cited := make([]Fact, 0, len(cw.Axes))
	for _, axis := range cw.Axes {
		axis = strings.TrimSpace(axis)
		if axis == "" {
			continue
		}
		cited = append(cited, fact("capability.axis", axis, "capability_budget"))
	}
	if len(cited) == 0 {
		return false, nil, ""
	}
	return true, cited, strings.Join(cw.Axes, "+")
}

func hasPrivilegedPort(ports []uint16) bool {
	for _, port := range ports {
		if port > 0 && port < 1024 {
			return true
		}
	}
	return false
}

// secretOutbound reviews increased disclosure; public inbound content and trusted destinations are exempt.
func secretOutbound(f Facts, p Posture) (bool, []Fact, string) {
	if f.Payload == nil {
		return false, nil, ""
	}
	if !f.Payload.Held && !f.Payload.IssuerUnverified {
		if f.Payload.Source == SecretSourcePublicInbound && f.Payload.Surface != "visual_perception" {
			return false, nil, ""
		}
		if f.Payload.DestinationTrusted || p.ReleasesChatSecretLocally(f.Payload) {
			return false, nil, ""
		}
	}
	cited := []Fact{
		fact("secret.rule", firstNonEmpty(f.Payload.RuleTitle, f.Payload.RuleID), "payload_lens"),
		fact("secret.surface", f.Payload.Surface, "payload_lens"),
		fact("secret.source", secretSourceValue(f.Payload.Source), "payload_provenance"),
	}
	if f.Payload.IssuerUnverified {
		cited = append(cited, fact(FactSecretIssuerUnverified, "true", "managed_response"))
	}
	if f.Payload.SourceKind != "" {
		cited = append(cited, fact("secret.source_kind", f.Payload.SourceKind, "payload_provenance"))
	}
	if f.Payload.SourceTool != "" {
		cited = append(cited, fact("secret.source_tool", f.Payload.SourceTool, "payload_provenance"))
	}
	if f.Payload.Occurrences > 1 {
		cited = append(cited, fact("secret.occurrences", strconv.Itoa(f.Payload.Occurrences), "payload_lens"))
	}
	if f.Payload.ChatGenerated {
		cited = append(cited, fact("secret.origin", "generated for this chat", "managed_secret"))
	}
	if f.Payload.Held {
		cited = append(cited, fact("secret.custody", "a value you stored", "managed_secret"))
	}
	return true, cited, f.Payload.RuleID
}

func secretSourceValue(source SecretSource) string {
	if source == "" {
		return string(SecretSourceUnknown)
	}
	return string(source)
}

func consentDrift(f Facts) (bool, []Fact, string) {
	if f.Consent == nil || !f.Consent.DefinitionChanged {
		return false, nil, ""
	}
	return true, []Fact{
		fact("consent.tool", f.Consent.Tool, "mcp_pin"),
		fact("consent.state", "definition changed since it was approved", "mcp_pin"),
	}, "definition_changed"
}

// Unobserved channels require review at every posture. Direct-IP reuse lasts only for the chat.
func unobservedChannel(f Facts) (bool, []Fact, string) {
	if f.ProcessAccess != "" || f.Containment.HostExecution || f.Containment.ProcessControl || f.Containment.CredentialStore {
		covered := f.LeasedExact || f.ExecutionCapabilityLeased
		if !covered {
			subject := string(UnobservedProcessControl)
			if f.Containment.CredentialStore && !f.Containment.ProcessControl {
				subject = string(UnobservedCredentialStore)
			}
			if f.ProcessAccess != "" {
				subject = string(UnobservedNativeProcess) + ":" + string(f.ProcessAccess)
			}
			if f.Containment.HostExecution {
				subject = string(UnobservedHostExecution)
			}
			cited := []Fact{fact(FactBoundaryExecution, subject, "host")}
			return true, append(cited, unheldPathRules(f)...), subject
		}
		if f.Containment.HostExecution || f.ProcessAccess != "" {
			return false, nil, ""
		}
	}

	// A boundary that did not apply is not leasable: direct IP and socket sets
	// are grantable capabilities, "no boundary ran" is a machine fact.
	if f.Containment.SpawnsProcess && !f.Containment.FSJailed {
		return true, append([]Fact{
			fact("boundary.applied", "no", "confine"),
			fact("boundary.visibility", "neither writes nor destinations are observed", "confine"),
		}, unheldPathRules(f)...), string(UnobservedUnconfined)
	}
	if f.Leased && f.Containment.SocketCount == 0 {
		return false, nil, ""
	}
	switch {
	case f.Containment.DirectIP && !f.Leased:
		return true, []Fact{
			fact(FactBoundaryEgress, EgressDirectIP, "confine"),
			fact("boundary.visibility", "destinations are not observed", "confine"),
		}, EgressDirectIP
	case f.Containment.SocketCount > 0:
		// The producer subtracts bound socket authority. An action lease cannot
		// authorize a newly captured local-service object.
		return true, []Fact{
			fact("boundary.sockets", strconv.Itoa(f.Containment.SocketCount), "confine"),
			fact("boundary.visibility", "effects inside the service are not observed", "confine"),
		}, UnobservedSocketsPrefix + f.Containment.SocketPathsDigest
	}
	return false, nil, ""
}

func unheldPathRules(f Facts) []Fact {
	var cited []Fact
	for _, rule := range f.Containment.UnheldPathRules {
		cited = append(cited, fact(FactUnheldPathRule, rule, "rule"))
	}
	return cited
}

// authorityMisuse reviews declared external or local effects. External effects require network reachability.
// Severity controls posture eligibility; untagged rules count as external.
// Every match in force is cited, each with the files it matched.
func authorityMisuse(f Facts) (bool, []Fact, string) {
	if f.LeasedExact {
		return false, nil, ""
	}
	var cited []Fact
	for _, match := range f.Detections {
		if !match.InForce(f.Containment) {
			continue
		}
		reaches := match.reachesExternal(f.Containment)
		cited = append(cited,
			fact("detection.rule", firstNonEmpty(match.RuleTitle, match.RuleID), "detection_pack"),
			fact("detection.pack", match.PackID, "detection_pack"),
			fact(FactKeyEffectClass, detectionEffectClass(match, reaches), "detection_pack"),
			fact("effect.location", string(EffectLocationOf(reaches)), "detection_pack"),
			fact("effect.recovery", string(EffectRecoveryOf(match.Unrecoverable)), "detection_pack"),
		)
		cited = append(cited, ruleFileFacts(match.Files, "detection_pack")...)
	}
	return len(cited) > 0, cited, ""
}

// rulesInForce names each matched rule as a reason of its own, most severe first.
func rulesInForce(f Facts) []string {
	var subjects []string
	for _, match := range f.Detections {
		if match.InForce(f.Containment) {
			subjects = append(subjects, match.PackID+"/"+match.RuleID)
		}
	}
	return subjects
}

func ruleFileFacts(files []RuleFile, source string) []Fact {
	var facts []Fact
	for _, file := range files {
		facts = append(facts, fact(FactKeyFilePath, file.Path, source), fact(FactKeyFileMode, string(file.Mode), source))
	}
	return facts
}

// InForce reports whether the declared effect is possible inside the containment.
func (m Match) InForce(c Containment) bool {
	return m.Local || m.reachesExternal(c)
}

func (m Match) reachesExternal(c Containment) bool {
	return m.External && c.Egress != EgressDeny
}

// detectionEffectClass reports the boundary a match can reach.
func detectionEffectClass(m Match, reaches bool) string {
	effect := "changes something on this machine"
	if reaches {
		effect = "reaches an external system"
	}
	if m.Unrecoverable {
		effect += " and cannot be undone"
	}
	return effect
}

// concerns says whether a filesystem gate asks about this crossing. Granted
// path geometry alone silences it; a host, tool, or MCP lease does not.
func (t FileTarget) concerns(gate api.ApprovalGate) bool {
	if gate == api.GateSensitiveLocation {
		// Protected subjects ask inside attached roots too.
		return t.ProtectedSubject || t.OutsideRoots && t.Sensitive
	}
	asks := api.GateOutsideRootsWrite
	if t.Mode == ModeRead {
		asks = api.GateOutsideRootsRead
	}
	return gate == asks && t.OutsideRoots && !t.WithinConfinement
}

// crossings lists the target and the others of its action.
func (t FileTarget) crossings() []FileTarget {
	first := t
	first.Others = nil
	return append([]FileTarget{first}, t.Others...)
}

// concerned lists the crossings that any of the gates asks about.
func (f Facts) concerned(gates ...api.ApprovalGate) []FileTarget {
	if f.File == nil || f.FileLeased {
		return nil
	}
	return slices.DeleteFunc(f.File.crossings(), func(t FileTarget) bool {
		return !slices.ContainsFunc(gates, t.concerns)
	})
}

// reviewedFile is the one set of crossings the fired gates ask about, most
// severe first. The card's subjects, choices and grants all come from it.
func reviewedFile(f Facts, fired []api.ApprovalGate) *FileTarget {
	if !IsFilesystem(fired[0]) {
		return nil
	}
	targets := f.concerned(fired...)
	for i := range targets {
		if exists := targets[i].Exists; exists != nil {
			value := *exists
			targets[i].Exists = &value
		}
	}
	first := targets[0]
	first.Others = targets[1:]
	return &first
}

func sensitiveLocation(f Facts) (bool, []Fact, string) {
	targets := f.concerned(api.GateSensitiveLocation)
	facts := fileFacts(targets)
	for _, target := range targets {
		if target.OnlyHolds {
			continue // The title names a place that this action does not read.
		}
		catalog := fact("location.catalog", firstNonEmpty(target.CatalogTitle, target.CatalogID, "protected path"), "sensitive_locations")
		if !slices.Contains(facts, catalog) {
			facts = append(facts, catalog)
		}
	}
	return len(targets) > 0, facts, ""
}

func outsideRootsWrite(f Facts) (bool, []Fact, string) {
	targets := f.concerned(api.GateOutsideRootsWrite)
	return len(targets) > 0, fileFacts(targets), ""
}

func outsideRootsRead(f Facts) (bool, []Fact, string) {
	targets := f.concerned(api.GateOutsideRootsRead)
	return len(targets) > 0, fileFacts(targets), ""
}

// sensitiveSubjects names each matched location as a reason of its own. One
// location without a name leaves the gate without a reason to quiet.
func sensitiveSubjects(f Facts) []string {
	var subjects []string
	for _, target := range f.concerned(api.GateSensitiveLocation) {
		if target.CatalogID == "" {
			return nil
		}
		if !slices.Contains(subjects, target.CatalogID) {
			subjects = append(subjects, target.CatalogID)
		}
	}
	return subjects
}

// outsideFolders names each folder a gate asks about as a reason of its own.
func outsideFolders(gate api.ApprovalGate) func(Facts) []string {
	return func(f Facts) []string {
		var subjects []string
		for _, target := range f.concerned(gate) {
			if subject := string(target.Mode) + ":" + filepath.Dir(target.Path); !slices.Contains(subjects, subject) {
				subjects = append(subjects, subject)
			}
		}
		return subjects
	}
}

// fileFacts names every crossing, each path followed by what happens to it.
func fileFacts(targets []FileTarget) []Fact {
	var facts []Fact
	for _, target := range targets {
		facts = append(facts, oneFileFacts(target)...)
	}
	return facts
}

func oneFileFacts(t FileTarget) []Fact {
	path := t.Path
	if t.ResolvedPath != "" {
		path = t.ResolvedPath
	}
	facts := []Fact{
		fact(FactKeyFilePath, path, "boundary"),
		fact(FactKeyFileMode, string(t.Mode), "boundary"),
		fact("file.state", "named by the tool, nothing has happened yet", "tool_args"),
	}
	// Only a missing target is notable; an existing one cites no existence fact.
	if t.Exists != nil && !*t.Exists {
		facts = append(facts, fact(FactKeyFileExists, "this path doesn't exist", "boundary"))
	}
	return facts
}

// RetrievalCovers reports whether a retrieval capability's contract covers
// this dial. Choosing among displayed links can carry a short value out, so a
// displayed link is covered only while the chat is known to hold no credential.
func (f Facts) RetrievalCovers() bool {
	d := f.Destination
	if d == nil {
		return false
	}
	if d.Retrieval {
		return true
	}
	return d.DisplayedLink && f.Ran.Has(ProducerExposure) && !f.SecretExposed
}

// agentChosenOutbound reviews the first contact with a destination nobody
// configured once the chat has read content this app did not author, or
// cannot say whether it has: after that the agent's choice may not be its
// own. A readable request is reviewed like a tunnel, since its method does not
// show that it only retrieves.
func agentChosenOutbound(f Facts, p Posture) (bool, []Fact, string) {
	if f.Destination == nil || f.Leased || f.RequestConsented || f.Destination.Configured || f.RetrievalCovers() {
		return false, nil, ""
	}
	if !f.Destination.FirstUseThisSession {
		return false, nil, ""
	}
	if f.Ran.Has(ProducerIngestion) && !f.UntrustedIngested {
		return false, nil, ""
	}
	if p.QuietsPublicRegistry(f) {
		return false, nil, ""
	}
	reason := "sends a request to a destination you did not configure"
	if f.Destination.Opaque {
		reason = "opens an opaque tunnel to a destination you did not configure"
	}
	origin := "chosen by the agent, not configured"
	if f.Destination.DisplayedLink {
		origin = "a link from a page this chat read, not configured"
	}
	cited := []Fact{
		fact("destination.host", endpointLabel(*f.Destination), "egress_broker"),
		fact("destination.origin", origin, "egress_broker"),
		fact(FactKeyEffectClass, reason, "egress_broker"),
	}
	if registry := f.Destination.PublicRegistry; registry != "" {
		cited = append(cited, fact("destination.registry", "public package registry: "+registry, "package_registries"))
	}
	// Cite exposure only where it withdrew a baseline.
	withdrawn := f.Destination.PublicRegistry != "" || f.Destination.DisplayedLink
	if f.Ran.Has(ProducerExposure) && f.SecretExposed && withdrawn {
		cited = append(cited, fact(FactKeySessionState, "this chat has read credential-class content", "exposure_ledger"))
	}
	// Cite ingestion only when its producer reported.
	if f.Ran.Has(ProducerIngestion) && f.UntrustedIngested {
		cited = append(cited, fact(FactKeySessionState,
			"this chat has read content this app did not author", "evidence_ledger"))
	}
	return true, cited, f.Destination.Host
}

// secretExposedOutbound reviews sends after credential-class content enters
// the chat. Screening a readable request for recognized secrets does not show
// it carries none, so readable requests ask too; a retrieval capability's
// payloads keep their own screening.
func secretExposedOutbound(f Facts) (bool, []Fact, string) {
	if f.Destination == nil || f.Leased || f.RequestConsented || !f.SecretExposed || f.RetrievalCovers() {
		return false, nil, ""
	}
	return true, []Fact{
		fact("destination.host", endpointLabel(*f.Destination), "egress_broker"),
		fact(FactKeySessionState, "this chat has read credential-class content", "exposure_ledger"),
		fact(FactKeyEffectClass, "sends content out while a credential is in context", "egress_broker"),
	}, f.Destination.Host
}

// firstHost confirms each first contact at Strict, retrieval included, except
// an endpoint the capability declared before it ran.
func firstHost(f Facts) (bool, []Fact, string) {
	if f.Destination == nil || f.Leased || f.RequestConsented || !f.Destination.FirstUseThisSession || f.Destination.Declared {
		return false, nil, ""
	}
	return true, []Fact{
		fact("destination.host", endpointLabel(*f.Destination), "egress_broker"),
		fact(FactKeyDestinationState, "first connection to this host in this chat", "egress_broker"),
	}, f.Destination.Host
}

func mcpUnleased(f Facts) (bool, []Fact, string) {
	if f.MCP == nil || f.Leased {
		return false, nil, ""
	}
	return true, []Fact{
		fact("mcp.tool", f.MCP.Tool, "registry"),
	}, f.MCP.Tool
}

// userRule fires on an ask the person authored. The host made no risk judgement
// here, so the card says whose rules they were and what each matched.
func userRule(f Facts) (bool, []Fact, string) {
	if len(f.UserRules) == 0 {
		return false, nil, ""
	}
	var cited []Fact
	for _, rule := range f.UserRules {
		cited = append(cited,
			fact("rule.pattern", rule.Pattern, SourceApprovalRules),
			fact("rule.category", rule.Category, SourceApprovalRules),
		)
		if rule.Subject != "" {
			cited = append(cited, fact("rule.matched", rule.Subject, SourceApprovalRules))
		}
		cited = append(cited, ruleFileFacts(rule.Files, SourceApprovalRules)...)
	}
	return true, append(cited, ruleFileFacts(f.RuledChanges, SourceActionFiles)...), ""
}

// unreadCommand fires where a rule could hold for a command that nobody can name
// before it runs. A deny rule asks here too, since it may be about another command.
func unreadCommand(f Facts) (bool, []Fact, string) {
	start := f.UnreadStart
	if start == nil || f.Leased {
		return false, nil, ""
	}
	cited := []Fact{fact(FactCommandStartedBy, start.Program, "argv")}
	if start.PersonRule {
		cited = append(cited, fact(FactRuleLayer, RuleLayerPerson, "approval_rules"))
	}
	if start.ProjectRule {
		cited = append(cited, fact(FactRuleLayer, RuleLayerProject, "approval_rules"))
	}
	return true, cited, start.Program
}

func userRuleReasons(f Facts) []string {
	var out []string
	for _, rule := range f.UserRules {
		if reason := rule.Category + ":" + rule.Pattern; !slices.Contains(out, reason) {
			out = append(out, reason)
		}
	}
	return out
}

func endpointLabel(e Endpoint) string {
	host := strings.TrimSpace(e.Host)
	if host == "" {
		return ""
	}
	if e.Opaque && e.Port > 0 {
		return host + ":" + strconv.Itoa(int(e.Port))
	}
	return host
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// UnsealedDecision requests review when gate evaluation is missing.
func UnsealedDecision() *Decision {
	return &Decision{
		Primary: api.GateIncompleteFacts,
		Cited: []Fact{
			fact("gate", "approval gate not yet constructed", "boot"),
		},
	}
}
