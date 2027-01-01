package endpointprobe

import (
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/readiness"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/timelayout"
)

const (
	protocolHTTP = "http"
	protocolTCP  = "tcp"
)

// target is one endpoint and how it is asked.
type target struct {
	protocol, method string
	// address is the URL, or the host of a tcp target.
	address string
	port    uint16
	// local means that reaching it takes permission for a port of this machine.
	local bool
}

// parseTarget reads an http or https URL, or HOST:PORT on this machine. method
// is what the query names, or empty.
func parseTarget(text, method string) (target, bool) {
	if strings.Contains(text, "://") {
		address, err := outboundhttp.NormalizeURL(text)
		if err != nil {
			return target{}, false
		}
		port, err := outboundhttp.EffectivePort(address)
		if err != nil {
			return target{}, false
		}
		if method == "" {
			method = "GET"
		}
		address.Scheme, address.Host = strings.ToLower(address.Scheme), net.JoinHostPort(strings.ToLower(address.Hostname()), strconv.Itoa(int(port)))
		return target{protocol: protocolHTTP, method: method, address: address.String(), port: port, local: egress.SyntacticLoopback(address.Hostname())},
			method == "GET" || method == "HEAD"
	}
	host, service, err := net.SplitHostPort(text)
	if err != nil {
		return target{}, false
	}
	port, err := strconv.ParseUint(service, 10, 16)
	if err != nil || port == 0 || !egress.SyntacticLoopback(host) {
		return target{}, false
	}
	if address, err := netip.ParseAddr(host); err == nil {
		host = address.Unmap().String()
	}
	return target{protocol: protocolTCP, address: strings.ToLower(host), port: uint16(port), local: true}, method == ""
}

func (t target) endpoint() string { return net.JoinHostPort(t.address, strconv.Itoa(int(t.port))) }

func (t target) host() string {
	if parsed, err := url.Parse(t.address); err == nil && t.protocol == protocolHTTP {
		return parsed.Hostname()
	}
	return t.address
}

func (s *series) row(name string) recordrelations.EndpointReadinessRow {
	row := recordrelations.EndpointReadinessRow{
		Target: name, Protocol: s.target.protocol, Method: s.target.method, ProbeGeneration: s.generation,
		ObservedAt: new(timelayout.Format(s.observed)), RowUntrusted: true,
	}
	answered := s.answer.Verdict == readiness.Answered
	if s.target.protocol == protocolHTTP && answered {
		row.Status = new(int64(s.answer.Status))
		answered = s.answer.Status >= 200 && s.answer.Status <= 399
	}
	if answered {
		row.Ready = 1
	}
	return row
}
