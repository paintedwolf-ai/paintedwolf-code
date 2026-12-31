package loopwake

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func screenWaitURLs(ctx context.Context, deps WaitToolDeps, tctx tools.ToolContext, conditions []awaitstore.Condition) error {
	if deps.SecretMatcher == nil || deps.SecretMatcher.Inert() {
		return nil
	}
	ctx = secretmatch.WithAskAttribution(ctx, secretmatch.AskAttribution{
		SessionID: tctx.Identity.SessionID, RootSessionID: rootSessionID(tctx), ProjectID: tctx.Identity.ProjectID,
		ProjectDir: tctx.ActiveRootPath(), ToolCallID: tctx.Identity.ToolCallID,
	})
	for _, condition := range conditions {
		if condition.Kind != string(WaitTriggerHTTPReady) {
			continue
		}
		matches := deps.SecretMatcher.ScreenContext(ctx, condition.URL)
		if len(matches) == 0 {
			continue
		}
		match := matches[0]
		return &toolrejection.ToolReject{Code: policycode.WaitProbeSecretUnsupported, Data: map[string]any{
			"surface": "wait_probe", "rule_id": match.RuleID, "shape": match.GenericShape,
		}}
	}
	return nil
}

func parseHTTPWaitTarget(rawURL string) (*url.URL, uint16, error) {
	target, err := outboundhttp.NormalizeURL(rawURL)
	if err != nil {
		return nil, 0, fmt.Errorf("http_ready: %w", err)
	}
	port, err := parseHTTPWaitPort(target)
	if err != nil {
		return nil, 0, err
	}
	return target, port, nil
}

func parseHTTPWaitPort(target *url.URL) (uint16, error) {
	if target == nil {
		return 0, fmt.Errorf("http_ready: invalid url")
	}
	if rawPort := target.Port(); rawPort != "" {
		parsed, err := strconv.ParseUint(rawPort, 10, 16)
		if err != nil || parsed == 0 {
			return 0, fmt.Errorf("http_ready port must be within 1..65535")
		}
		return uint16(parsed), nil
	}
	if strings.HasSuffix(target.Host, ":") {
		return 0, fmt.Errorf("http_ready port must be within 1..65535")
	}
	switch strings.ToLower(target.Scheme) {
	case "https":
		return 443, nil
	case "http":
		return 80, nil
	default:
		return 0, fmt.Errorf("http_ready: url must use http or https")
	}
}

// The lease records only the local ports named by its probes. A grant without
// a port restriction covers each of them, but an empty lease grants nothing.
func validatedProbePorts(conditions []awaitstore.Condition, tctx tools.ToolContext) ([]uint16, error) {
	var ports []uint16
	for _, condition := range conditions {
		var port uint16
		switch WaitTrigger(condition.Kind) {
		case WaitTriggerTimer, WaitTriggerNextWorkerDone, WaitTriggerAllWorkersIdle, WaitTriggerOverlayPromote, WaitTriggerScanDone, WaitTriggerProcessDone, WaitTriggerWatchMatch, WaitTriggerProgramDone:
			continue
		case WaitTriggerPortReady:
			port = condition.Port
			if port == 0 {
				return nil, waitRequestReject(fmt.Errorf("port_ready requires a port from 1 to 65535"))
			}
		case WaitTriggerHTTPReady:
			target, targetPort, err := parseHTTPWaitTarget(condition.URL)
			if err != nil {
				return nil, waitRequestReject(err)
			}
			if !egress.SyntacticLoopback(target.Hostname()) {
				continue
			}
			port = targetPort
		}
		allowed := tctx.Local.LoopbackConnectPorts
		if !tctx.Local.LoopbackConnectGranted || (len(allowed) > 0 && !slices.Contains(allowed, port)) {
			return nil, &toolrejection.ToolReject{Code: policycode.SandboxTryLoopbackConnect, Data: map[string]any{"port": port}}
		}
		if !slices.Contains(ports, port) {
			ports = append(ports, port)
		}
	}
	return ports, nil
}

func rootSessionID(tctx tools.ToolContext) string {
	if root := strings.TrimSpace(tctx.Identity.ParentSessionID); root != "" {
		return root
	}
	return strings.TrimSpace(tctx.Identity.SessionID)
}

func validateProfileConditions(profile string, conditions []awaitstore.Condition, profiles map[string]map[string]bool) error {
	if len(profiles) == 0 {
		return nil
	}
	allowed := profiles[strings.TrimSpace(profile)]
	for _, condition := range conditions {
		if !allowed[condition.Kind] {
			kinds := make([]string, 0, len(allowed))
			for kind, enabled := range allowed {
				if enabled {
					kinds = append(kinds, kind)
				}
			}
			sort.Strings(kinds)
			return &toolrejection.ToolReject{Code: policycode.WaitConditionNotAllowed, Data: map[string]any{"condition": condition.Kind, "profile": profile, "wait_allowed_conditions": kinds}}
		}
	}
	return nil
}
