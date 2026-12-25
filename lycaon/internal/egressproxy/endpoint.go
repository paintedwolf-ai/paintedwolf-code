package egressproxy

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/hostscope"
)

// Transport identifies which broker front door observed a destination.
type Transport string

const (
	TransportHTTPConnect Transport = "http_connect"
	TransportHTTPRequest Transport = "http_request"
	TransportSocksTCP    Transport = "socks_tcp"
)

// AllTransports returns every broker transport egressproxy admits.
func AllTransports() []Transport {
	return []Transport{TransportHTTPConnect, TransportHTTPRequest, TransportSocksTCP}
}

// Valid reports whether t is a transport admitted by AllTransports.
func (t Transport) Valid() bool {
	return slices.Contains(AllTransports(), t)
}

// Opaque reports whether this transport hands the broker an unreadable byte
// stream. For an opaque transport the destination port is the protocol being
// authorized, so every surface that names one — card copy, grant identity,
// verdict cache — reads this single answer.
func (t Transport) Opaque() bool {
	switch t {
	case TransportSocksTCP, TransportHTTPConnect:
		return true
	case "", TransportHTTPRequest:
		return false
	default:
		return true
	}
}

// Endpoint is a broker-internal destination identity.
type Endpoint struct {
	// Inherited marks a destination reached by a process an earlier command left
	// running, which this action now answers for. The action did not make the
	// request, so its receipt must not read as though it did.
	Inherited     bool
	Transport     Transport
	Host          hostscope.Host
	Port          uint16
	RequestMethod string // plain HTTP only; empty for CONNECT and SOCKS
	RequestPath   string // escaped path without query; plain HTTP only
}

// ParseHTTPEndpoint parses host or host:port for an HTTP front door.
// Port defaults to 443 for http_connect and 80 for http_request when absent.
func ParseHTTPEndpoint(hostport string, transport Transport) (Endpoint, error) {
	if !transport.Valid() {
		return Endpoint{}, fmt.Errorf("invalid transport %q", transport)
	}
	hostport = strings.TrimSpace(hostport)
	if hostport == "" {
		return Endpoint{}, fmt.Errorf("empty host")
	}
	def := uint16(443)
	if transport == TransportHTTPRequest {
		def = 80
	}
	ep, err := normalizeHostPort(hostport, def)
	if err != nil {
		return Endpoint{}, err
	}
	ep.Transport = transport
	return ep, nil
}

// ParseSocksEndpoint builds an endpoint from a SOCKS CONNECT destination.
func ParseSocksEndpoint(atyp byte, addr []byte, port uint16) (Endpoint, error) {
	if !TransportSocksTCP.Valid() {
		return Endpoint{}, fmt.Errorf("invalid transport %q", TransportSocksTCP)
	}
	if port == 0 {
		return Endpoint{}, fmt.Errorf("zero port")
	}
	host, err := parseSocksAddress(atyp, addr)
	if err != nil {
		return Endpoint{}, err
	}
	return Endpoint{
		Transport: TransportSocksTCP,
		Host:      host,
		Port:      port,
	}, nil
}

// ParseTCPEndpoint normalizes a host and non-zero port for an opaque TCP stream.
func ParseTCPEndpoint(host string, port uint16) (Endpoint, error) {
	if !TransportSocksTCP.Valid() {
		return Endpoint{}, fmt.Errorf("invalid transport %q", TransportSocksTCP)
	}
	if port == 0 {
		return Endpoint{}, fmt.Errorf("zero port")
	}
	if len(host) == 0 || len(host) > maxSocksDomainLen {
		return Endpoint{}, fmt.Errorf("invalid host length")
	}
	parsed, err := hostscope.ParseHost(host)
	if err != nil {
		return Endpoint{}, err
	}
	return Endpoint{
		Transport: TransportSocksTCP,
		Host:      parsed,
		Port:      port,
	}, nil
}

// String returns a stable debug form without secrets.
func (e Endpoint) String() string {
	if e.Port == 0 {
		return string(e.Transport) + "://" + e.Host.String()
	}
	return string(e.Transport) + "://" + net.JoinHostPort(e.Host.String(), strconv.Itoa(int(e.Port)))
}

// DialAddr returns host:port for net.Dial.
func (e Endpoint) DialAddr() string {
	return net.JoinHostPort(e.Host.DialName(), strconv.Itoa(int(e.Port)))
}

func normalizeHostPort(hostport string, defaultPort uint16) (Endpoint, error) {
	if strings.ContainsAny(hostport, "\x00\r\n\t") || !utf8.ValidString(hostport) {
		return Endpoint{}, fmt.Errorf("invalid host")
	}
	host := hostport
	port := defaultPort
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		host = h
		if strings.HasPrefix(hostport, "[") {
			addr, parseErr := netip.ParseAddr(host)
			if parseErr != nil || !addr.Is6() {
				return Endpoint{}, fmt.Errorf("malformed hostport")
			}
		}
		n, err := parsePort(p)
		if err != nil {
			return Endpoint{}, err
		}
		port = n
	} else if strings.HasPrefix(hostport, "[") {
		if !strings.HasSuffix(hostport, "]") {
			return Endpoint{}, fmt.Errorf("malformed hostport")
		}
		host = hostport
	}
	parsed, err := hostscope.ParseHost(host)
	if err != nil {
		return Endpoint{}, err
	}
	if port == 0 {
		return Endpoint{}, fmt.Errorf("zero port")
	}
	return Endpoint{Host: parsed, Port: port}, nil
}

func parsePort(raw string) (uint16, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, fmt.Errorf("empty port")
	}
	n, err := strconv.ParseUint(raw, 10, 16)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("invalid port")
	}
	return uint16(n), nil
}

func parseSocksAddress(atyp byte, addr []byte) (hostscope.Host, error) {
	switch atyp {
	case 0x01:
		if len(addr) != 4 {
			return hostscope.Host{}, fmt.Errorf("invalid ipv4 address")
		}
		return hostscope.ParseHost(netip.AddrFrom4([4]byte(addr)).String())
	case 0x04:
		if len(addr) != 16 {
			return hostscope.Host{}, fmt.Errorf("invalid ipv6 address")
		}
		return hostscope.ParseHost(netip.AddrFrom16([16]byte(addr)).String())
	case 0x03:
		if len(addr) == 0 || len(addr) > 255 {
			return hostscope.Host{}, fmt.Errorf("invalid domain length")
		}
		domain := string(addr)
		if !utf8.ValidString(domain) || strings.ContainsAny(domain, "\x00\r\n\t") {
			return hostscope.Host{}, fmt.Errorf("invalid domain")
		}
		return hostscope.ParseHost(domain)
	default:
		return hostscope.Host{}, fmt.Errorf("unsupported address type")
	}
}
