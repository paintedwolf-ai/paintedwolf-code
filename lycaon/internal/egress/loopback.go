package egress

import (
	"net/netip"
	"strings"
)

// loopbackName is reserved for the loopback interface by RFC 6761.
const loopbackName = "localhost"

// StaticCaptureOrigin is the synthetic HTTP origin a page capture gives project
// files. Nothing serves it, so no reader can open it.
const StaticCaptureOrigin = "http://lycaon.capture/"

// foldHostSpelling normalizes syntax that does not change host identity.
func foldHostSpelling(host string) string {
	host = strings.TrimSpace(host)
	if len(host) > 1 && strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	host = strings.TrimSuffix(host, ".")
	return strings.ToLower(host)
}

// LoopbackLiteral reports whether host is a loopback address literal.
func LoopbackLiteral(host string) bool {
	folded := foldHostSpelling(host)
	if folded == "" {
		return false
	}
	addr, err := netip.ParseAddr(folded)
	return err == nil && addr.Unmap().IsLoopback()
}

// SyntacticLoopback reports whether host explicitly names loopback.
func SyntacticLoopback(host string) bool {
	if foldHostSpelling(host) == loopbackName {
		return true
	}
	return LoopbackLiteral(host)
}

// LocalTargetHost reports whether host names a local destination that reaches
// loopback listeners, including RFC 6761 *.localhost subdomains and unspecified
// wildcard address literals (0.0.0.0, ::, ::ffff:0.0.0.0) in addition to
// SyntacticLoopback.
func LocalTargetHost(host string) bool {
	if SyntacticLoopback(host) {
		return true
	}
	folded := strings.TrimRight(foldHostSpelling(host), ".")
	if folded == "" {
		return false
	}
	if folded == loopbackName || strings.HasSuffix(folded, "."+loopbackName) {
		return true
	}
	addr, err := netip.ParseAddr(folded)
	if err != nil {
		return false
	}
	unmapped := addr.Unmap()
	return unmapped.IsLoopback() || unmapped.IsUnspecified()
}

// ParseLocalTargetAddr returns the unmapped IP literal when host is a local IP
// address, or an invalid netip.Addr with ok=true when host is a loopback name
// (localhost or *.localhost) that may resolve to either IPv4 or IPv6 loopback.
// Non-local hosts return ok=false.
func ParseLocalTargetAddr(host string) (netip.Addr, bool) {
	if !LocalTargetHost(host) {
		return netip.Addr{}, false
	}
	if addr, err := netip.ParseAddr(foldHostSpelling(host)); err == nil {
		return addr.Unmap(), true
	}
	return netip.Addr{}, true
}
