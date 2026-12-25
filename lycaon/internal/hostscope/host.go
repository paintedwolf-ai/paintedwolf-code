package hostscope

import (
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// Host is a destination in the one spelling that rules, approvals and dials
// share. Only ParseHost produces one; the zero value names no destination.
type Host struct {
	name string
	// gateway is the NAT64 address the host was reached through, if any.
	gateway netip.Addr
}

// String returns the host without brackets.
func (h Host) String() string { return h.name }

// IsZero reports whether h names no destination.
func (h Host) IsZero() bool { return h.name == "" }

// DialName is what to connect to: the host itself, or the NAT64 address that
// leads to it.
func (h Host) DialName() string {
	if h.gateway.IsValid() {
		return h.gateway.String()
	}
	return h.name
}

var errInvalidHost = errors.New("invalid host")

// NumericHostError refuses a host that resolvers read as an IPv4 address but
// that is not written as one.
type NumericHostError struct {
	Host string
	// Address is the IPv4 address resolvers take Host for, when they agree on one.
	Address netip.Addr
}

func (e *NumericHostError) Error() string {
	if e.Address.IsValid() {
		return fmt.Sprintf("%q is an IPv4 address in an unusual form; write it as %s", e.Host, e.Address)
	}
	return fmt.Sprintf("%q ends in a number but does not name one IPv4 address; write four decimal numbers without leading zeros", e.Host)
}

var nat64Prefix = netip.MustParsePrefix("64:ff9b::/96")

// ParseHost reads a host name or address, with or without IPv6 brackets.
func ParseHost(raw string) (Host, error) {
	host := strings.TrimSpace(raw)
	if host == "" {
		return Host{}, errors.New("empty host")
	}
	if strings.ContainsAny(host, "\x00\r\n\t") || !utf8.ValidString(host) {
		return Host{}, errInvalidHost
	}
	inner, opened := strings.CutPrefix(host, "[")
	inner, closed := strings.CutSuffix(inner, "]")
	if opened != closed {
		return Host{}, errInvalidHost
	}
	if addr, err := netip.ParseAddr(inner); err == nil {
		if opened && !addr.Is6() {
			return Host{}, errInvalidHost
		}
		return addressHost(addr)
	}
	if opened {
		return Host{}, errInvalidHost
	}
	return nameHost(host)
}

// addressHost names an address. One that carries an IPv4 address is that IPv4
// host, for rules and decisions alike.
func addressHost(addr netip.Addr) (Host, error) {
	// A zone names an interface on this host, never a destination.
	if addr.Zone() != "" {
		return Host{}, errInvalidHost
	}
	addr = addr.Unmap()
	if nat64Prefix.Contains(addr) {
		bytes := addr.As16()
		return Host{name: netip.AddrFrom4([4]byte(bytes[12:])).String(), gateway: addr}, nil
	}
	return Host{name: addr.String()}, nil
}

func nameHost(host string) (Host, error) {
	host = strings.TrimSuffix(host, ".")
	if host == "" {
		return Host{}, errors.New("empty host")
	}
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return Host{}, errInvalidHost
	}
	ascii = strings.ToLower(ascii)
	// Re-validate the normalized ASCII form: golang.org/x/net/idna checks the
	// bidi rule against pre-mapped runes during ToASCII, so a non-RTL rune that
	// maps to an RTL rune (such as U+2135 ALEF SYMBOL -> U+05D0) can produce a
	// punycode label that idna.Lookup.ToASCII rejects when parsed again.
	if roundTrip, err := idna.Lookup.ToASCII(ascii); err != nil || roundTrip != ascii {
		return Host{}, errInvalidHost
	}
	if !dnsName(ascii) || strings.Contains(ascii, "/") {
		return Host{}, errInvalidHost
	}
	if addr, err := netip.ParseAddr(ascii); err == nil {
		return addressHost(addr)
	}
	if err := RefuseNumericHost(ascii); err != nil {
		return Host{}, err
	}
	return Host{name: ascii}, nil
}

// RefuseNumericHost returns a NumericHostError for a host whose last label is a
// number unless it is a plain IPv4 address. Some resolvers read such text as an
// address, so as a name it would reach a destination no rule was asked about.
func RefuseNumericHost(host string) error {
	name := strings.TrimSuffix(strings.TrimSpace(host), ".")
	if !numericLabel(name[strings.LastIndexByte(name, '.')+1:]) {
		return nil
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return nil
	}
	return &NumericHostError{Host: host, Address: looseIPv4(name)}
}

func numericLabel(label string) bool {
	if label == "" {
		return false
	}
	if digits, ok := cutHexPrefix(label); ok {
		return strings.Trim(digits, "0123456789abcdefABCDEF") == ""
	}
	return strings.Trim(label, "0123456789") == ""
}

func cutHexPrefix(label string) (string, bool) {
	if digits, ok := strings.CutPrefix(label, "0x"); ok {
		return digits, true
	}
	return strings.CutPrefix(label, "0X")
}

// looseIPv4 reads one to four decimal or hexadecimal numbers as inet_aton does:
// the last fills the bytes the others leave. It reads no leading zeros, which
// macOS takes as decimal and Linux as octal.
func looseIPv4(name string) netip.Addr {
	parts := strings.Split(name, ".")
	if len(parts) > 4 {
		return netip.Addr{}
	}
	var value uint64
	for i, part := range parts {
		base := 10
		if digits, ok := cutHexPrefix(part); ok {
			part, base = "0"+digits, 16
		} else if len(part) > 1 && part[0] == '0' {
			return netip.Addr{}
		}
		width := 8
		if i == len(parts)-1 {
			width = 8 * (4 - i)
		}
		number, err := strconv.ParseUint(part, base, width)
		if err != nil {
			return netip.Addr{}
		}
		value = value<<width | number
	}
	return netip.AddrFrom4([4]byte{byte(value >> 24), byte(value >> 16), byte(value >> 8), byte(value)})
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
