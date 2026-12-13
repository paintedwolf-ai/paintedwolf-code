package toolexecution

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/destconfig"
	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/pkgregistry"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// configuredBy names the user configuration that declares a host.
func (e *Network) configuredBy(projectDir, host string) string {
	if e == nil || e.destinations == nil {
		return ""
	}
	name, _ := e.destinations.Configured(projectDir, host)
	return name
}

// publicRegistry names the catalogued public package registry serving host.
func (e *Network) publicRegistry(host string) string {
	if e == nil {
		return ""
	}
	registry, _ := e.registries.ForHost(host)
	return registry.Title
}

// ResolveEgress gates an observed destination before dialing.
func (e *Network) ResolveEgress(ctx context.Context, cmd confine.EgressCommand, ep egressproxy.Endpoint, detection *confine.EgressDetectionCitation) bool {
	return e.resolveEgress(ctx, cmd, ep, detection)
}

// resolveEgress gates an observed destination before dialing. Decision errors deny the dial.
func (e *Network) resolveEgress(ctx context.Context, cmd confine.EgressCommand, ep egressproxy.Endpoint, detection *confine.EgressDetectionCitation) bool {
	if e == nil || e.Approvals.checkpointMgr == nil {
		return false
	}
	ctx = authzledger.WithInvocation(ctx, cmd.SessionID, cmd.RootSessionID, cmd.ToolCallID)
	raise, needsAsk, clean := e.evaluateEgress(ctx, cmd, ep, detection)
	if !needsAsk {
		if clean {
			e.recordAuditedVisit(ctx, raise.facts.RetrievalCovers(), raise.action.Scope.ChatSession(), ep.Host)
		} else {
			e.recordHostVisit(ctx, raise.facts.RetrievalCovers(), raise.action.Scope.ChatSession(), ep.Host)
		}
		return true
	}

	final := e.raiseEgressCard(ctx, raise)
	if final == nil {
		return false
	}
	allowed := hitl.CheckpointAuthorizes(final)
	e.settleEgressDecision(ctx, raise, allowed, final)
	return allowed
}

// evaluateEgress evaluates one endpoint against the egress gate without raising a card.
func (e *Network) evaluateEgress(ctx context.Context, cmd confine.EgressCommand, ep egressproxy.Endpoint, detection *confine.EgressDetectionCitation) (egressRaise, bool, bool) {
	subject := egressAskFor(cmd, ep, detection)
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:     networkEgressTool,
			Args:     subject.Args,
			ActionID: cmd.EffectActionID(),
		},
		Presentation: hitl.ActionPresentation{
			PresentationTool: strings.TrimSpace(cmd.ToolName),
			Command:          strings.TrimSpace(cmd.CommandLine),
			EstimatedImpact:  subject.Impact,
		},
		Scope: hitl.ActionScope{
			ProjectID:     cmd.ProjectID,
			ProjectDir:    cmd.ProjectDir,
			SessionID:     cmd.SessionID,
			RootSessionID: cmd.RootSessionID,
		},
		Execution: hitl.ActionExecution{
			Contained: subject.Contained,
		},
	}

	facts := gate.Facts{
		Stage: gate.StagePreDial,
		Ran: gate.ProducerContainment | gate.ProducerDestination |
			gate.ProducerLease | gate.ProducerRule | gate.ProducerDetection,
		Containment: gate.Containment{FSJailed: true, Egress: gate.EgressProxy},
		// First use waits on the chat's exposure and ingestion, read below.
		Destination: destinationFact(cmd, ep, e.configuredBy(cmd.ProjectDir, ep.Host), e.publicRegistry(ep.Host)),
		Leased:      e.egressLeaseCovers(ctx, action) || e.loopbackLeaseCovers(ctx, cmd, ep),
		// Only an HTTP hop's admission carries request consent.
		RequestConsented: egressgate.RequestConsented(ctx, ep.Host, ep.Port),
	}
	if cmd.UserRule != nil {
		facts.UserRule = &gate.UserRule{
			Category: cmd.UserRule.Category,
			Pattern:  cmd.UserRule.Pattern,
			Subject:  cmd.UserRule.Subject,
		}
	}
	var approvalMatches []hitl.ApprovalRuleMatch
	if cmd.UserRule != nil {
		approvalMatches = []hitl.ApprovalRuleMatch{{
			Category: cmd.UserRule.Category, Pattern: cmd.UserRule.Pattern, Effect: "ask",
			UnitID: cmd.UserRule.UnitID, PackID: cmd.UserRule.PackID, Scope: cmd.UserRule.Scope,
		}}
	}
	if e.Secrets.secretExposure != nil {
		exposed, err := e.Secrets.secretExposure(ctx, action.Scope.ChatSession())
		if err == nil {
			facts.Ran |= gate.ProducerExposure
			facts.SecretExposed = exposed
		}
	}
	if e.Secrets.untrustedIngestion != nil {
		ingested, err := e.Secrets.untrustedIngestion(ctx, action.Scope.ChatSession())
		if err == nil {
			facts.Ran |= gate.ProducerIngestion
			facts.UntrustedIngested = ingested
		}
	}
	var det *hitl.DetectionMatch
	if detection != nil {
		det = &hitl.DetectionMatch{
			PackID:        detection.PackID,
			RuleID:        detection.RuleID,
			RuleTitle:     detection.RuleTitle,
			Level:         detection.Level,
			External:      detection.External,
			Local:         detection.Local,
			Unrecoverable: detection.Unrecoverable,
			Tagged:        detection.Tagged,
			CorrelationID: detection.CorrelationID,
		}
		// Authority-misuse rules apply to both local and external effects.
		facts.Detection = &gate.Match{
			PackID: det.PackID, RuleID: det.RuleID, RuleTitle: det.RuleTitle, Level: det.Level,
			External: det.External || !det.Tagged, Local: det.Local,
			Unrecoverable: det.Unrecoverable || !det.Tagged,
		}
	}

	// Whether a retrieval contract covers the dial depends on exposure, and
	// decides which earlier contacts make the host familiar.
	covered := facts.RetrievalCovers()
	clean := facts.Ran.Has(gate.ProducerIngestion) && !facts.UntrustedIngested
	facts.Destination.FirstUseThisSession = e.firstUseThisSession(covered, action.Scope.ChatSession(), ep.Host, clean)
	verdict, decision := gate.Evaluate(facts, e.egressPosture(cmd))
	raise := egressRaise{
		cmd: cmd, ep: ep, action: action, subject: subject, decision: decision, facts: facts,
		detection: det, matches: approvalMatches,
	}
	return raise, verdict == gate.Ask, clean
}

// firstUseThisSession is whether the chat has not reached host in this way: a
// dial its retrieval contract covers by any means, any other dial by its own.
// A retrieved source never makes the agent's own send to that host familiar,
// and a dial allowed only because the chat was clean vouches for its host
// only while it still is. A missing ledger is first use.
func (e *Network) firstUseThisSession(retrievalCovered bool, chatSessionID, host string, clean bool) bool {
	if e == nil || e.hostLedger == nil {
		return true
	}
	contact := e.hostLedger.SessionContacts(chatSessionID)[strings.ToLower(strings.TrimSpace(host))]
	switch {
	case retrievalCovered:
		return contact == evidence.ContactNone
	case clean:
		return contact < evidence.ContactAudited
	}
	return contact != evidence.ContactOwn
}

// recordHostVisit records a reviewed allowed dial, keeping one a retrieval
// contract covers apart from the chat's own.
func (e *Network) recordHostVisit(ctx context.Context, retrievalCovered bool, chatSessionID, host string) {
	e.recordContact(ctx, retrievalCovered, chatSessionID, host, evidence.ContactOwn)
}

// recordAuditedVisit records a dial allowed while the chat had read nothing
// untrusted.
func (e *Network) recordAuditedVisit(ctx context.Context, retrievalCovered bool, chatSessionID, host string) {
	e.recordContact(ctx, retrievalCovered, chatSessionID, host, evidence.ContactAudited)
}

func (e *Network) recordContact(ctx context.Context, retrievalCovered bool, chatSessionID, host string, contact evidence.Contact) {
	if e == nil || e.hostLedger == nil {
		return
	}
	if retrievalCovered {
		contact = evidence.ContactRetrieval
	}
	_ = e.hostLedger.RecordContact(ctx, chatSessionID, host, contact)
}

// egressLeaseCovers is true only when a chat or durable grant covers the destination.
func (e *Network) egressLeaseCovers(_ context.Context, action hitl.ProposedAction) bool {
	if e == nil || e.Approvals.approvalGate == nil {
		return false
	}
	return e.Approvals.approvalGate.GrantCovers(action)
}

// loopbackLeaseCovers accepts address literals; the broker checks the resolved address before dialing.
func (e *Network) loopbackLeaseCovers(ctx context.Context, cmd confine.EgressCommand, ep egressproxy.Endpoint) bool {
	if e == nil || e.Boundary.sessionLoopbackGrant == nil || !egress.LoopbackLiteral(ep.Host) {
		return false
	}
	granted, ports := e.Boundary.sessionLoopbackGrant(ctx, cmd.SessionID, cmd.RootSessionID)
	return granted && axisPortsCovered(ports, []uint16{ep.Port})
}

// egressPosture reads the ask-line that applies to the attributed project.
func (e *Network) egressPosture(cmd confine.EgressCommand) gate.Posture {
	if e.egressPostureFor == nil {
		return gate.DefaultPosture
	}
	return e.egressPostureFor(cmd.ProjectDir)
}

func (e *Network) SetSessionHostLedger(l SessionHostLedger) {
	if e != nil {
		e.hostLedger = l
	}
}

func (e *Network) SetDestinationConfig(r *destconfig.Registry) {
	if e != nil {
		e.destinations = r
	}
}

func (e *Network) SetPackageRegistries(c *pkgregistry.Catalog) {
	if e != nil {
		e.registries = c
	}
}

func (e *Network) SetEgressPostureSource(fn func(projectDir string) gate.Posture) {
	if e != nil {
		e.egressPostureFor = fn
	}
}

type preRunEgressTarget struct {
	ep           egressproxy.Endpoint
	recipientIDs []string
	cmd          confine.EgressCommand
	origin       string
}

type preRunEgressApproval struct {
	recipientIDs []string
	cmd          confine.EgressCommand
	ep           egressproxy.Endpoint
	detection    *confine.EgressDetectionCitation
	raise        egressRaise
}

func preparePreRunEgress(
	e *Executor,
	prepCtx context.Context,
	tool string,
	args map[string]any,
	tc tools.ToolContext,
) ([]*hitl.PreparedApproval, []preRunEgressApproval, error) {
	if e == nil || e.Network == nil || e.Approvals == nil || e.Approvals.checkpointMgr == nil {
		return nil, nil, nil
	}
	if e.Capabilities != nil && e.Capabilities.approvalsDisabled != nil && e.Capabilities.approvalsDisabled(tc.ActiveRootPath()) {
		return nil, nil, nil
	}
	targets := knownPreRunEgressTargets(tool, args, tc)
	if len(targets) == 0 {
		return nil, nil, nil
	}
	var reviews []*hitl.PreparedApproval
	var pending []preRunEgressApproval
	for _, target := range targets {
		if preRunRecipientsReviewed(prepCtx, target.recipientIDs) {
			continue
		}
		decision := confine.DecidePreRunEgress(prepCtx, target.cmd, target.ep, target.origin)
		if decision.Decided {
			if !decision.Allowed {
				return nil, nil, preRunEgressDenial(tool, args, tc, decision)
			}
			continue
		}
		cmd := target.cmd
		cmd.UserRule = decision.Rule
		raise, needsAsk, _ := e.Network.evaluateEgress(prepCtx, cmd, target.ep, decision.Detection)
		if !needsAsk {
			continue
		}
		_, err := e.Approvals.raiseAndWaitToolApproval(prepCtx, e.Network.egressToolApprovalRaise(raise))
		if err == nil {
			continue
		}
		var review *hitl.PreparedApproval
		if errors.As(err, &review) {
			reviews = append(reviews, review)
			pending = append(pending, preRunEgressApproval{
				recipientIDs: target.recipientIDs,
				cmd:          cmd,
				ep:           target.ep,
				detection:    decision.Detection,
				raise:        raise,
			})
			continue
		}
		return nil, nil, err
	}
	return reviews, pending, nil
}

func commitPreRunEgressApprovals(e *Executor, ctx context.Context, approvals []preRunEgressApproval) {
	if e == nil || e.Network == nil || len(approvals) == 0 {
		return
	}
	for _, item := range approvals {
		for _, id := range item.recipientIDs {
			egressgate.ApproveRecipient(ctx, id)
		}
		confine.RecordApprovedEgressAction(item.cmd, item.ep, item.detection)
		e.Network.recordHostVisit(ctx, item.raise.facts.RetrievalCovers(), item.raise.action.ChatSession(), item.raise.ep.Host)
	}
}

func preRunRecipientsReviewed(ctx context.Context, ids []string) bool {
	for _, id := range ids {
		if egressgate.RecipientReviewed(ctx, id) {
			return true
		}
	}
	return false
}

func knownPreRunEgressTargets(tool string, args map[string]any, tc tools.ToolContext) []preRunEgressTarget {
	type endpointKey struct {
		host string
		port uint16
	}
	var out []preRunEgressTarget
	seen := map[endpointKey]bool{}
	cmd := preRunEgressCommand(tool, args, tc)
	origin := confine.EgressOriginConfinedProxy
	if tool == "http_request" {
		origin = confine.EgressOriginAttributedHost
	}

	addTarget := func(ep egressproxy.Endpoint, recipientIDs []string) {
		host := strings.ToLower(strings.TrimSpace(ep.Host))
		key := endpointKey{host: host, port: ep.Port}
		if host == "" || seen[key] {
			return
		}
		seen[key] = true
		out = append(out, preRunEgressTarget{
			ep:           ep,
			recipientIDs: recipientIDs,
			cmd:          cmd,
			origin:       origin,
		})
	}

	if tool == "http_request" {
		if dest, err := egressgate.ParseHTTPRequestTarget(args); err == nil && dest.UnixSocket == "" && dest.URL != nil {
			if ep, ok := httpEndpointForURL(dest.URL, dest.Method); ok {
				var ids []string
				if dest.RecipientID != "" {
					ids = []string{dest.RecipientID}
				}
				addTarget(ep, ids)
			}
		}
	}

	if request, reject := capabilityrequest.ParseCapabilityRequest(args); reject == nil && request != nil && request.DirectIP != nil {
		for _, raw := range request.DirectIP.DeclaredDestinations {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				continue
			}
			if strings.Contains(raw, "://") {
				if target, err := outboundhttp.NormalizeURL(raw); err == nil && target != nil {
					if ep, ok := httpEndpointForURL(target, "GET"); ok {
						recipientID, _ := secretmatch.HTTPDestination(target)
						var ids []string
						if recipientID != "" {
							ids = []string{recipientID}
						}
						addTarget(ep, ids)
					}
				}
				continue
			}
			ep, err := egressproxy.ParseHTTPEndpoint(raw, egressproxy.TransportHTTPConnect)
			if err != nil || ep.Host == "" {
				continue
			}
			addTarget(ep, recipientIDsForHostPort(ep.Host, ep.Port))
		}
	}

	return out
}

func preRunEgressCommand(tool string, args map[string]any, tc tools.ToolContext) confine.EgressCommand {
	if tool == "http_request" {
		return tools.HTTPRequestEgressAttribution(tc)
	}
	return tools.CommandEgressIdentity(tc, tool, commandsurface.PrimaryCommandLine(args, nil))
}

func httpEndpointForURL(target *url.URL, method string) (egressproxy.Endpoint, bool) {
	host := strings.ToLower(strings.TrimSpace(target.Hostname()))
	if host == "" {
		return egressproxy.Endpoint{}, false
	}
	port := target.Port()
	if port == "" {
		port = strconv.Itoa(int(outboundhttp.DefaultPort(target.Scheme)))
	}
	ep, err := egressproxy.ParseHTTPEndpoint(net.JoinHostPort(host, port), egressproxy.TransportHTTPRequest)
	if err != nil {
		return egressproxy.Endpoint{}, false
	}
	method = strings.ToUpper(strings.TrimSpace(method))
	if method == "" {
		method = "GET"
	}
	path := target.EscapedPath()
	if path == "" {
		path = "/"
	}
	ep.RequestMethod = method
	ep.RequestPath = path
	return ep, true
}

func recipientIDsForHostPort(host string, port uint16) []string {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return nil
	}
	var ids []string
	addScheme := func(scheme string) {
		u := &url.URL{Scheme: scheme, Host: host}
		if port != 0 && port != outboundhttp.DefaultPort(scheme) {
			u.Host = net.JoinHostPort(host, strconv.Itoa(int(port)))
		}
		if id, _ := secretmatch.HTTPDestination(u); id != "" {
			ids = append(ids, id)
		}
	}
	switch port {
	case 80:
		addScheme("http")
	case 443, 0:
		addScheme("https")
		addScheme("http")
	default:
		addScheme("https")
		addScheme("http")
	}
	return ids
}

// preRunEgressDenial reports a dial decided against before the run: an
// authored deny names its rule; otherwise package execution reached past its
// declared destinations.
func preRunEgressDenial(tool string, args map[string]any, tc tools.ToolContext, decision confine.EgressPreDialDecision) *toolrejection.ToolReject {
	if rule := decision.Rule; rule != nil {
		return approvalRuleDeniedReject(tool, tc.Identity.Agent, "", commandsurface.PrimaryCommandLine(args, nil), []hitl.ApprovalRuleMatch{{
			Category: rule.Category, Pattern: rule.Pattern, Effect: "deny",
			UnitID: rule.UnitID, PackID: rule.PackID, Scope: rule.Scope,
		}})
	}
	return &toolrejection.ToolReject{
		Code: isolation.CodeRemotePackageCapabilityDenied,
		Data: map[string]any{"command": commandsurface.PrimaryCommandLine(args, nil), "reason": decision.Reason},
	}
}
