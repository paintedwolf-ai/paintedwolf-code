package egressproxy_test

import (
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/egressproxy"
)

func TestParseHTTPEndpointDefaults(t *testing.T) {
	ep, err := egressproxy.ParseHTTPEndpoint("Example.COM", egressproxy.TransportHTTPConnect)
	if err != nil || ep.Host != "example.com" || ep.Port != 443 {
		t.Fatalf("connect default: ep=%+v err=%v", ep, err)
	}
	ep, err = egressproxy.ParseHTTPEndpoint("example.com:8080", egressproxy.TransportHTTPRequest)
	if err != nil || ep.Port != 8080 || ep.Transport != egressproxy.TransportHTTPRequest {
		t.Fatalf("request port: ep=%+v err=%v", ep, err)
	}
	ep, err = egressproxy.ParseHTTPEndpoint("[2001:db8::1]:443", egressproxy.TransportHTTPConnect)
	if err != nil || ep.Host != "2001:db8::1" || ep.Port != 443 {
		t.Fatalf("ipv6: ep=%+v err=%v", ep, err)
	}
	ep, err = egressproxy.ParseHTTPEndpoint("[2001:db8::1]", egressproxy.TransportHTTPRequest)
	if err != nil || ep.Host != "2001:db8::1" || ep.Port != 80 {
		t.Fatalf("ipv6 default port: ep=%+v err=%v", ep, err)
	}
	ep, err = egressproxy.ParseHTTPEndpoint("Example.COM.", egressproxy.TransportHTTPConnect)
	if err != nil || ep.Host != "example.com" {
		t.Fatalf("rooted DNS name: ep=%+v err=%v", ep, err)
	}
}

func TestParseSocksEndpoint(t *testing.T) {
	ep, err := egressproxy.ParseSocksEndpoint(0x01, []byte{1, 2, 3, 4}, 5432)
	if err != nil || ep.Port != 5432 || ep.Transport != egressproxy.TransportSocksTCP {
		t.Fatalf("ipv4: ep=%+v err=%v", ep, err)
	}
	if _, err := egressproxy.ParseSocksEndpoint(0x03, []byte("db.example"), 0); err == nil {
		t.Fatal("zero port must fail")
	}
}

func TestParseTCPEndpoint(t *testing.T) {
	ep, err := egressproxy.ParseTCPEndpoint("GitHub.COM.", 22)
	if err != nil || ep.Host != "github.com" || ep.Port != 22 || ep.Transport != egressproxy.TransportSocksTCP {
		t.Fatalf("domain: ep=%+v err=%v", ep, err)
	}
	ep, err = egressproxy.ParseTCPEndpoint("2001:db8::1", 2222)
	if err != nil || ep.Host != "2001:db8::1" || ep.Port != 2222 {
		t.Fatalf("ipv6: ep=%+v err=%v", ep, err)
	}
	for _, badHost := range []string{"", strings.Repeat("a", 256), "fe80::1%lo0", "bad..host"} {
		if _, err := egressproxy.ParseTCPEndpoint(badHost, 22); err == nil {
			t.Fatalf("ParseTCPEndpoint(%q) succeeded", badHost)
		}
	}
	if _, err := egressproxy.ParseTCPEndpoint("github.com", 0); err == nil {
		t.Fatal("zero port succeeded")
	}
}

// Every entrance spells a host the same way, so rules and decisions written for
// it apply however it is named.
func TestEveryEntranceNamesOneHostOneWay(t *testing.T) {
	entrances := map[string]func(host string) (egressproxy.Endpoint, error){
		"connect": func(host string) (egressproxy.Endpoint, error) {
			return egressproxy.ParseHTTPEndpoint(net.JoinHostPort(host, "443"), egressproxy.TransportHTTPConnect)
		},
		"request": func(host string) (egressproxy.Endpoint, error) {
			return egressproxy.ParseHTTPEndpoint(net.JoinHostPort(host, "443"), egressproxy.TransportHTTPRequest)
		},
		"stream": func(host string) (egressproxy.Endpoint, error) {
			return egressproxy.ParseTCPEndpoint(host, 443)
		},
		"socks name": func(host string) (egressproxy.Endpoint, error) {
			return egressproxy.ParseSocksEndpoint(0x03, []byte(host), 443)
		},
		"socks address": func(host string) (egressproxy.Endpoint, error) {
			addr, err := netip.ParseAddr(host)
			switch {
			case err != nil:
				return egressproxy.ParseSocksEndpoint(0x03, []byte(host), 443)
			case addr.Is4():
				return egressproxy.ParseSocksEndpoint(0x01, addr.AsSlice(), 443)
			default:
				return egressproxy.ParseSocksEndpoint(0x04, addr.AsSlice(), 443)
			}
		},
	}
	spellings := map[string][]string{
		"192.0.2.10":  {"192.0.2.10", "::ffff:192.0.2.10", "::ffff:c000:20a", "::FFFF:C000:020A"},
		"127.0.0.1":   {"127.0.0.1", "::ffff:127.0.0.1"},
		"2001:db8::1": {"2001:db8::1", "2001:DB8:0:0::1"},
		"example.com": {"example.com", "Example.COM", "example.com."},
	}
	for entrance, parse := range entrances {
		for want, hosts := range spellings {
			for _, host := range hosts {
				ep, err := parse(host)
				if err != nil || ep.Host != want {
					t.Errorf("%s: %q is host %q, err %v; want %q", entrance, host, ep.Host, err, want)
				}
			}
		}
	}
}

// One trailing dot roots a name; otherwise a host keeps DNS's label and name
// limits. An address carries no interface zone.
func TestParseHTTPEndpointRefusesHostsDNSCannotName(t *testing.T) {
	for _, in := range []string{"[fe80::1%eth0]:443", "[::% ]", "fe80::1%lo", ".", "..", "..:443", "a..b", ".example.com", "example.com..", strings.Repeat("a", 64) + ".com",
		strings.Repeat("t", 60) + "‣", strings.Repeat("abcdefgh.", 28) + "com"} {
		if ep, err := egressproxy.ParseHTTPEndpoint(in, egressproxy.TransportHTTPConnect); err == nil {
			t.Fatalf("ParseHTTPEndpoint(%q) = %+v, want refusal", in, ep)
		}
	}
}

// Non-ASCII hosts whose UTS #46 mapping introduces RTL runes that violate the
// bidi rule must be refused rather than emitting a punycode host whose dial
// address ParseHTTPEndpoint cannot parse back.
func TestParseHTTPEndpointIDNANormalizationRoundTrip(t *testing.T) {
	refused := []string{
		"⅄ℵ",                 // nightly fuzz corpus 99e51b61e24ee86c (mapped to xn--4db961l)
		"㌽ℵ",                 // nightly fuzz corpus b21acc490c34c18d (mapped to xn--4db140tddand5e)
		"⅄ℵ:443",             // with explicit port
		"㌽ℵ:8080",            // with explicit port
		"aℵ",                 // ASCII L + U+2135 ALEF SYMBOL (-> U+05D0 R)
		"aℶ",                 // ASCII L + U+2136 BET SYMBOL (-> U+05D1 R)
		"aℷ",                 // ASCII L + U+2137 GIMEL SYMBOL (-> U+05D2 R)
		"aℸ",                 // ASCII L + U+2138 DALET SYMBOL (-> U+05D3 R)
		"⅄ℵ.example.com",     // multi-label with offending label
		"xn--4db961l",        // punycode form of ⅄ℵ
		"xn--4db140tddand5e", // punycode form of ㌽ℵ
	}
	for _, transport := range []egressproxy.Transport{egressproxy.TransportHTTPConnect, egressproxy.TransportHTTPRequest} {
		for _, in := range refused {
			if ep, err := egressproxy.ParseHTTPEndpoint(in, transport); err == nil {
				t.Fatalf("ParseHTTPEndpoint(%q, %q) = %+v, want refusal", in, transport, ep)
			}
		}
	}
	for _, domain := range []string{"⅄ℵ", "㌽ℵ", "aℵ"} {
		if ep, err := egressproxy.ParseSocksEndpoint(0x03, []byte(domain), 443); err == nil {
			t.Fatalf("ParseSocksEndpoint(0x03, %q, 443) = %+v, want refusal", domain, ep)
		}
	}

	accepted := []struct {
		in   string
		want string
	}{
		{in: "bücher.example.com", want: "xn--bcher-kva.example.com"},
		{in: "ℵ", want: "xn--4db"},
		{in: "אבג.example.com", want: "xn--4dbcd.example.com"},
	}
	for _, tc := range accepted {
		ep, err := egressproxy.ParseHTTPEndpoint(tc.in, egressproxy.TransportHTTPConnect)
		if err != nil {
			t.Fatalf("ParseHTTPEndpoint(%q): %v", tc.in, err)
		}
		if ep.Host != tc.want {
			t.Fatalf("ParseHTTPEndpoint(%q).Host = %q, want %q", tc.in, ep.Host, tc.want)
		}
		again, err := egressproxy.ParseHTTPEndpoint(ep.DialAddr(), ep.Transport)
		if err != nil || again != ep {
			t.Fatalf("ParseHTTPEndpoint(%q) dial addr %q round-trip = %+v, %v; want %+v", tc.in, ep.DialAddr(), again, err, ep)
		}
	}
}
