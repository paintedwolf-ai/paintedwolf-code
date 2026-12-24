package egressproxy

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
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
	Host          string // normalized, no brackets for IPv6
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
	normalized, err := normalizeHost(host)
	if err != nil {
		return Endpoint{}, err
	}
	return Endpoint{
		Transport: TransportSocksTCP,
		Host:      normalized,
		Port:      port,
	}, nil
}

// String returns a stable debug form without secrets.
func (e Endpoint) String() string {
	if e.Port == 0 {
		return string(e.Transport) + "://" + e.Host
	}
	return string(e.Transport) + "://" + net.JoinHostPort(e.Host, strconv.Itoa(int(e.Port)))
}

// DialAddr returns host:port for net.Dial.
func (e Endpoint) DialAddr() string {
	return net.JoinHostPort(e.Host, strconv.Itoa(int(e.Port)))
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
	host, err := normalizeHost(host)
	if err != nil {
		return Endpoint{}, err
	}
	if port == 0 {
		return Endpoint{}, fmt.Errorf("zero port")
	}
	return Endpoint{Host: host, Port: port}, nil
}

// normalizeHost is the one spelling of a host that rules and decisions see,
// whichever entrance it arrived through.
func normalizeHost(host string) (string, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return "", fmt.Errorf("empty host")
	}
	if strings.ContainsAny(host, "\x00\r\n\t") || !utf8.ValidString(host) {
		return "", fmt.Errorf("invalid host")
	}
	if strings.HasPrefix(host, "[") || strings.HasSuffix(host, "]") {
		if !strings.HasPrefix(host, "[") || !strings.HasSuffix(host, "]") {
			return "", fmt.Errorf("invalid host")
		}
		inner := strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
		addr, err := netip.ParseAddr(inner)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return "", fmt.Errorf("invalid host")
		}
		// An IPv4-mapped address is the IPv4 host, for rules and decisions alike.
		return addr.Unmap().String(), nil
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		// A zone names an interface on this host, never a destination.
		if addr.Zone() != "" {
			return "", fmt.Errorf("invalid host")
		}
		return addr.Unmap().String(), nil
	}
	host = strings.TrimSuffix(host, ".")
	if host == "" {
		return "", fmt.Errorf("empty host")
	}
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return "", fmt.Errorf("invalid host")
	}
	ascii = strings.ToLower(ascii)
	// Re-validate the normalized ASCII form: golang.org/x/net/idna checks the
	// bidi rule against pre-mapped runes during ToASCII, so a non-RTL rune that
	// maps to an RTL rune (such as U+2135 ALEF SYMBOL -> U+05D0) can produce a
	// punycode label that idna.Lookup.ToASCII rejects when parsed again.
	if roundTrip, err := idna.Lookup.ToASCII(ascii); err != nil || roundTrip != ascii {
		return "", fmt.Errorf("invalid host")
	}
	if !dnsName(ascii) || strings.Contains(ascii, "/") {
		return "", fmt.Errorf("invalid host")
	}
	return ascii, nil
}

// dnsName holds DNS's own limits: 1 to 63 bytes a label, 253 in all. One
// trailing dot, which roots a name, is removed before this check.
func dnsName(ascii string) bool {
	if ascii == "" || len(ascii) > 253 {
		return false
	}
	for _, label := range strings.Split(ascii, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
	}
	return true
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

func parseSocksAddress(atyp byte, addr []byte) (string, error) {
	switch atyp {
	case 0x01:
		if len(addr) != 4 {
			return "", fmt.Errorf("invalid ipv4 address")
		}
		return normalizeHost(netip.AddrFrom4([4]byte(addr)).String())
	case 0x04:
		if len(addr) != 16 {
			return "", fmt.Errorf("invalid ipv6 address")
		}
		return normalizeHost(netip.AddrFrom16([16]byte(addr)).String())
	case 0x03:
		if len(addr) == 0 || len(addr) > 255 {
			return "", fmt.Errorf("invalid domain length")
		}
		domain := string(addr)
		if !utf8.ValidString(domain) || strings.ContainsAny(domain, "\x00\r\n\t") {
			return "", fmt.Errorf("invalid domain")
		}
		return normalizeHost(domain)
	default:
		return "", fmt.Errorf("unsupported address type")
	}
}
