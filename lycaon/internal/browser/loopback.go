package browser

import (
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/egress"
)

// LoopbackPolicy controls which local loopback ports a page's requests may reach.
// When Enforced is false, CaptureFetch leaves loopback requests unchanged (the default
// for direct package-level callers that do not supply an invocation grant).
// When Enforced is true, loopback requests are blocked unless Granted is true and
// either Ports is empty (unnarrowed grant) or the destination port is in Ports.
type LoopbackPolicy struct {
	Enforced bool
	Granted  bool
	Ports    []uint16
}

// NewLoopbackPolicy returns an enforced loopback policy from an invocation's grant.
func NewLoopbackPolicy(granted bool, ports []uint16) LoopbackPolicy {
	return LoopbackPolicy{
		Enforced: true,
		Granted:  granted,
		Ports:    slices.Clone(ports),
	}
}

// IsLocalTargetHost reports whether host names a local loopback or unspecified
// destination that reaches local listeners (localhost, *.localhost per RFC 6761,
// 127.0.0.0/8, ::1, ::ffff:127.0.0.0/8, 0.0.0.0, ::, ::ffff:0.0.0.0).
func IsLocalTargetHost(host string) bool {
	trimmed := strings.TrimSpace(host)
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		trimmed = trimmed[1 : len(trimmed)-1]
	}
	folded := strings.ToLower(strings.TrimRight(trimmed, "."))
	if folded == "localhost" || strings.HasSuffix(folded, ".localhost") {
		return true
	}
	if addr, err := netip.ParseAddr(trimmed); err == nil {
		unmapped := addr.Unmap()
		return unmapped.IsLoopback() || unmapped.IsUnspecified()
	}
	return egress.SyntacticLoopback(trimmed)
}

// AllowsURL reports whether u is permitted under p. Non-local URLs are not
// governed by this policy and return true.
func (p LoopbackPolicy) AllowsURL(u *url.URL) bool {
	if !p.Enforced {
		return true
	}
	if u == nil || u.Host == "" {
		return true
	}
	host := u.Hostname()
	if !IsLocalTargetHost(host) {
		return true
	}
	port, ok := loopbackURLPort(u)
	if !ok {
		return false
	}
	return p.AllowsHostPort(host, port)
}

// AllowsHostPort reports whether a local host and port are permitted under p.
// Non-local hosts return true (caller decides whether external hosts are permitted).
func (p LoopbackPolicy) AllowsHostPort(host string, port uint16) bool {
	if !p.Enforced {
		return true
	}
	if !IsLocalTargetHost(host) {
		return true
	}
	if !p.Granted || port == 0 {
		return false
	}
	if len(p.Ports) == 0 {
		return true
	}
	return slices.Contains(p.Ports, port)
}

func loopbackURLPort(u *url.URL) (uint16, bool) {
	if explicit := u.Port(); explicit != "" {
		parsed, err := strconv.ParseUint(explicit, 10, 16)
		if err != nil || parsed == 0 {
			return 0, false
		}
		return uint16(parsed), true
	}
	switch strings.ToLower(strings.TrimSpace(u.Scheme)) {
	case "http", "ws":
		return 80, true
	case "https", "wss":
		return 443, true
	default:
		return 0, false
	}
}

func parseHostPortWithDefault(hostport, scheme string) (string, uint16, bool) {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" {
		return "", 0, false
	}
	host, portStr, err := net.SplitHostPort(hostport)
	if err == nil {
		parsed, perr := strconv.ParseUint(portStr, 10, 16)
		if perr != nil || parsed == 0 {
			return "", 0, false
		}
		return host, uint16(parsed), true
	}
	// Bare host without port (e.g. "localhost", "127.0.0.1", "[::1]").
	clean := hostport
	if strings.HasPrefix(clean, "[") && strings.HasSuffix(clean, "]") {
		clean = clean[1 : len(clean)-1]
	}
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case "http", "ws":
		return clean, 80, true
	case "https", "wss":
		return clean, 443, true
	default:
		return "", 0, false
	}
}

// IsLoopbackURL reports whether raw is http(s) with a local loopback or unspecified host.
func IsLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	return IsLocalTargetHost(u.Hostname())
}
