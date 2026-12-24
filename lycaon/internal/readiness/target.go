// Package readiness probes the endpoints that admitted subscriptions name.
// Reading an observation never sends traffic.
package readiness

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

// Protocol is how a target is probed.
type Protocol string

const (
	ProtocolHTTP Protocol = "http"
	ProtocolTCP  Protocol = "tcp"
)

// Target is one normalized endpoint. Its address can carry credentials, so it
// is stored and shown only through Screened.
type Target struct {
	protocol Protocol
	method   string
	address  string
	host     string
	port     uint16
}

// TargetError names the part of a target that cannot be probed.
type TargetError struct{ Reason string }

func (e *TargetError) Error() string { return e.Reason }

func invalidTarget(format string, args ...any) error {
	return &TargetError{Reason: fmt.Sprintf(format, args...)}
}

// ParseTarget normalizes a URL, probed over HTTP with GET unless method is
// HEAD, or a host:port, probed with a TCP connection and no method.
func ParseTarget(raw, method string) (Target, error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		return parseTCP(raw, method)
	}
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet && method != http.MethodHead {
		return Target{}, invalidTarget("an http target is probed with GET or HEAD, not %q", method)
	}
	u, err := outboundhttp.NormalizeURL(raw)
	if err != nil {
		return Target{}, invalidTarget("%s", err)
	}
	port, err := outboundhttp.EffectivePort(u)
	if err != nil {
		return Target{}, invalidTarget("%s", err)
	}
	host := normalHost(u.Hostname())
	u.Scheme, u.Host = strings.ToLower(u.Scheme), net.JoinHostPort(host, strconv.Itoa(int(port)))
	if u.Path == "" {
		u.Path = "/"
	}
	return Target{protocol: ProtocolHTTP, method: method, address: u.String(), host: host, port: port}, nil
}

func parseTCP(raw, method string) (Target, error) {
	if method != "" {
		return Target{}, invalidTarget("a tcp target takes no method")
	}
	host, rawPort, err := net.SplitHostPort(raw)
	if err != nil || host == "" {
		return Target{}, invalidTarget("a target is a URL or host:port")
	}
	port, err := strconv.ParseUint(rawPort, 10, 16)
	if err != nil || port == 0 {
		return Target{}, invalidTarget("a target needs a port from 1 to 65535")
	}
	host = normalHost(host)
	return Target{protocol: ProtocolTCP, address: net.JoinHostPort(host, strconv.FormatUint(port, 10)), host: host, port: uint16(port)}, nil
}

func normalHost(host string) string {
	if address, err := netip.ParseAddr(host); err == nil {
		return address.String()
	}
	return strings.ToLower(host)
}

// Screened is the target without credentials.
func (t Target) Screened() string {
	screened, _ := secretmatch.RedactURLCredentials(t.address)
	return screened
}

func (t Target) loopback() bool { return egress.SyntacticLoopback(t.host) }

// Grant is the set of loopback ports a session may reach.
type Grant struct {
	all   bool
	ports string
}

// EveryPort grants all loopback ports.
func EveryPort() Grant { return Grant{all: true} }

// Ports grants the listed loopback ports.
func Ports(ports ...uint16) Grant {
	ports = slices.Compact(slices.Sorted(slices.Values(ports)))
	named := make([]string, len(ports))
	for i, port := range ports {
		named[i] = strconv.Itoa(int(port))
	}
	return Grant{ports: strings.Join(named, ",")}
}

// Covers reports whether the grant opens a loopback port.
func (g Grant) Covers(port uint16) bool {
	if g.all {
		return true
	}
	for named := range strings.SplitSeq(g.ports, ",") {
		if named == strconv.Itoa(int(port)) {
			return true
		}
	}
	return false
}

// Authority is whose access a probe uses. Two subscriptions share a probe only
// when all of it is equal.
type Authority struct {
	SessionID, RootSessionID, ProjectID, ProjectDir, WorkspaceID, WorkerJobID string
	Loopback                                                                  Grant
}

// Subscription is what one probe series serves.
type Subscription struct {
	Target    Target
	Authority Authority
	// Freshness is the longest wait between probes. Zero means MaxInterval.
	Freshness time.Duration
}
