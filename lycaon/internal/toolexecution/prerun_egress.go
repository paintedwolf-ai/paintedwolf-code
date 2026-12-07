package toolexecution

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/tools"
)

type preRunEgressTarget struct {
	ep           egressproxy.Endpoint
	recipientIDs []string
	cmd          confine.EgressCommand
}

type preRunEgressApproval struct {
	recipientIDs []string
	raise        egressRaise
}

func (e *Executor) preparePreRunEgress(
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
		raise, needsAsk, _ := e.Network.evaluateEgress(prepCtx, target.cmd, target.ep, nil)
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
				raise:        raise,
			})
			continue
		}
		return nil, nil, err
	}
	return reviews, pending, nil
}

func (e *Executor) commitPreRunEgressApprovals(ctx context.Context, approvals []preRunEgressApproval) {
	if e == nil || e.Network == nil || len(approvals) == 0 {
		return
	}
	for _, item := range approvals {
		for _, id := range item.recipientIDs {
			egressgate.ApproveRecipient(ctx, id)
		}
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
	var out []preRunEgressTarget
	seen := map[string]bool{}
	seenHost := map[string]bool{}
	cmd := preRunEgressCommand(tool, args, tc)

	addTarget := func(ep egressproxy.Endpoint, recipientIDs []string) {
		host := strings.ToLower(strings.TrimSpace(ep.Host))
		key := host + ":" + strconv.Itoa(int(ep.Port))
		if host == "" || seen[key] {
			return
		}
		seen[key] = true
		seenHost[host] = true
		out = append(out, preRunEgressTarget{
			ep:           ep,
			recipientIDs: recipientIDs,
			cmd:          cmd,
		})
	}

	if tool == "http_request" {
		if unixSock, _ := args["unix_socket"].(string); strings.TrimSpace(unixSock) == "" {
			if rawURL := extractHTTPRequestURL(args); rawURL != "" {
				if target, err := outboundhttp.NormalizeURL(rawURL); err == nil && target != nil {
					if ep, ok := httpEndpointForURL(target, args); ok {
						recipientID, _ := secretmatch.HTTPDestination(target)
						var ids []string
						if recipientID != "" {
							ids = []string{recipientID}
						}
						addTarget(ep, ids)
					}
				}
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
					if ep, ok := httpEndpointForURL(target, nil); ok {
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
			ep, err := egressproxy.ParseHTTPEndpoint(raw, egressproxy.TransportHTTPRequest)
			if err != nil || ep.Host == "" {
				continue
			}
			// If a bare hostname without explicit port was already added via URL, skip the default-port duplicate.
			if !strings.Contains(raw, ":") && seenHost[strings.ToLower(strings.TrimSpace(ep.Host))] {
				continue
			}
			addTarget(ep, recipientIDsForHostPort(ep.Host, ep.Port))
		}
	}

	return out
}

func preRunEgressCommand(tool string, args map[string]any, tc tools.ToolContext) confine.EgressCommand {
	commandLine := commandsurface.PrimaryCommandLine(args, nil)
	if commandLine == "" && len(tc.Invocation.NativeStages) > 0 {
		parts := make([]string, 0, len(tc.Invocation.NativeStages))
		for _, stage := range tc.Invocation.NativeStages {
			if line := strings.TrimSpace(stage.CommandLine); line != "" {
				parts = append(parts, line)
			} else if len(stage.Argv) > 0 {
				parts = append(parts, strings.Join(stage.Argv, " "))
			}
		}
		commandLine = strings.Join(parts, " | ")
	}
	return confine.EgressCommand{
		SessionID:     tc.Identity.SessionID,
		RootSessionID: tc.ChatSessionID(),
		ProjectID:     tc.Identity.ProjectID,
		ProjectDir:    tc.ActiveRootPath(),
		ToolCallID:    tc.Identity.ToolCallID,
		Image:         tool,
		ToolName:      tool,
		CommandLine:   commandLine,
		ActionID:      tc.EffectActionID(),
	}
}

func extractHTTPRequestURL(args map[string]any) string {
	if raw, _ := args["url"].(string); strings.TrimSpace(raw) != "" {
		return strings.TrimSpace(raw)
	}
	switch ops := args["operands"].(type) {
	case []string:
		for _, op := range ops {
			if isHTTPURLCandidate(op) {
				return strings.TrimSpace(op)
			}
		}
	case []any:
		for _, raw := range ops {
			if op, ok := raw.(string); ok && isHTTPURLCandidate(op) {
				return strings.TrimSpace(op)
			}
		}
	}
	return ""
}

func isHTTPURLCandidate(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	lower := strings.ToLower(raw)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func httpEndpointForURL(target *url.URL, args map[string]any) (egressproxy.Endpoint, bool) {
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
	method := "GET"
	if args != nil {
		if m, _ := args["method"].(string); strings.TrimSpace(m) != "" {
			method = strings.ToUpper(strings.TrimSpace(m))
		}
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
