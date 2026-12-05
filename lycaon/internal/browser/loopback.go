package browser

import (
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

// AllowsURL reports whether u is permitted under p. Non-loopback URLs are not
// governed by this policy and return true.
func (p LoopbackPolicy) AllowsURL(u *url.URL) bool {
	if !p.Enforced || u == nil || u.Host == "" {
		return true
	}
	if !egress.SyntacticLoopback(u.Hostname()) {
		return true
	}
	if !p.Granted {
		return false
	}
	port, ok := loopbackURLPort(u)
	if !ok {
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

// IsLoopbackURL reports whether raw is http(s) with a loopback host (127.0.0.1, ::1, localhost).
func IsLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	return egress.SyntacticLoopback(u.Hostname())
}
