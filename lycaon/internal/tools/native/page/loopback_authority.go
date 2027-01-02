package page

import (
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/tools"
)

// loopbackPolicy converts the invocation's loopback grant into a browser fetch policy.
func loopbackPolicy(tctx tools.ToolContext) browser.LoopbackPolicy {
	return browser.NewLoopbackPolicy(tctx.Local.LoopbackConnectGranted, tctx.Local.LoopbackConnectPorts)
}

// requireLoopbackAuthority checks that loopback connect is granted for URL-mode targets.
func requireLoopbackAuthority(rawURL string, tctx tools.ToolContext) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil
	}
	port, ok := loopbackTargetPort(rawURL)
	if !ok {
		return nil
	}
	if tctx.Local.LoopbackConnectGranted && portGranted(tctx.Local.LoopbackConnectPorts, port) {
		return nil
	}
	return &toolrejection.ToolReject{
		Code: policycode.SandboxTryLoopbackConnect,
		Data: map[string]any{"port": port, "url": rawURL},
	}
}

// loopbackTargetPort returns the local port a page target names. A target that is
// not local is not this axis's business — the capture path refuses it on its own.
func loopbackTargetPort(rawURL string) (uint16, bool) {
	_, port, ok := loopbackTargetEndpoint(rawURL)
	return port, ok
}

// loopbackTargetEndpoint returns the parsed local target address (invalid for
// localhost names that can resolve to either family) and port a page target names.
func loopbackTargetEndpoint(rawURL string) (netip.Addr, uint16, bool) {
	target, err := url.Parse(rawURL)
	if err != nil || target.Host == "" {
		return netip.Addr{}, 0, false
	}
	addr, ok := egress.ParseLocalTargetAddr(target.Hostname())
	if !ok {
		return netip.Addr{}, 0, false
	}
	port := uint16(80)
	if strings.EqualFold(target.Scheme, "https") {
		port = 443
	}
	if explicit := target.Port(); explicit != "" {
		parsed, err := strconv.ParseUint(explicit, 10, 16)
		if err != nil || parsed == 0 {
			return netip.Addr{}, 0, false
		}
		port = uint16(parsed)
	}
	return addr, port, true
}

// portGranted reports whether a held grant reaches port. An unnarrowed grant is
// every local port, as the reviewed task rung says.
func portGranted(held []uint16, port uint16) bool {
	if len(held) == 0 {
		return true
	}
	for _, candidate := range held {
		if candidate == port {
			return true
		}
	}
	return false
}
