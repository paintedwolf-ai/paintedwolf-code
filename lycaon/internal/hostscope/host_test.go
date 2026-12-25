package hostscope

import (
	"errors"
	"net/netip"
	"strings"
	"testing"
)

// oneHost lists spellings of the same host, for connections and rules alike.
var oneHost = map[string][]string{
	"192.0.2.10":                {"192.0.2.10", "192.0.2.10.", " 192.0.2.10 ", "１９２.0.2.10", "::ffff:192.0.2.10", "[::FFFF:C000:020A]", "64:ff9b::192.0.2.10", "[64:FF9B::c000:20a]"},
	"2001:db8::1":               {"2001:db8::1", "[2001:DB8:0:0::1]", "2001:0db8::0001"},
	"example.com":               {"example.com", "Example.COM", "example.com."},
	"xn--bcher-kva.example.com": {"bücher.example.com", "BÜCHER.example.com.", "xn--bcher-kva.example.com"},
	"localhost":                 {"localhost", "LOCALHOST."},
}

func TestEverySpellingOfARuleCoversEverySpellingOfItsHost(t *testing.T) {
	for want, spellings := range oneHost {
		for _, written := range spellings {
			pattern, err := ParsePattern(written)
			if err != nil {
				t.Errorf("ParsePattern(%q): %v", written, err)
				continue
			}
			for name, others := range oneHost {
				for _, reached := range others {
					host, err := ParseHost(reached)
					if err != nil || host.String() != name {
						t.Errorf("ParseHost(%q) = %q, %v; want %q", reached, host, err, name)
						continue
					}
					if got := pattern.Matches(host); got != (name == want) {
						t.Errorf("a rule for %q covers %q: %v", written, reached, got)
					}
				}
			}
		}
	}
}

func TestDomainAndWildcardPatternsUseTheSharedSpelling(t *testing.T) {
	for pattern, hosts := range map[string]map[string]bool{
		"*.Example.COM.":       {"example.com": true, "api.example.com": true, "badexample.com": false},
		".bücher.example":      {"xn--bcher-kva.example": true, "a.bücher.example": true, "bucher.example": false},
		"api-*.Bücher.example": {"api-1.xn--bcher-kva.example": true, "web.xn--bcher-kva.example": false},
		"*":                    {"example.com": true, "2001:db8::1": true},
	} {
		parsed, err := ParsePattern(pattern)
		if err != nil {
			t.Errorf("ParsePattern(%q): %v", pattern, err)
			continue
		}
		for name, want := range hosts {
			host, err := ParseHost(name)
			if err != nil || parsed.Matches(host) != want {
				t.Errorf("%q covers %q: %v (%v), want %v", pattern, name, !want, err, want)
			}
		}
	}
	if everything, _ := ParsePattern("*"); everything.Matches(Host{}) {
		t.Error("a pattern covers a connection that names no host")
	}
}

// Systems disagree about leading zeros, so only the forms they agree on are
// answered with an address.
func TestUnusualNumberFormsAreRefusedWithTheFormToWrite(t *testing.T) {
	for host, address := range map[string]string{
		"0x7f.0.0.1": "127.0.0.1", "0xC0000208": "192.0.2.8", "127.1": "127.0.0.1", "192.0.520": "192.0.2.8", "3221225992": "192.0.2.8",
		"192.0.2.010": "", "0300.0.2.10": "", "192.0.2.08": "", "0177.1": "",
		"192.0.2.256": "", "1.2.3.4.5": "", "example.7": "", "example.0x10": "", "4294967296": "",
	} {
		for _, parse := range []func() error{
			func() error { _, err := ParseHost(host); return err },
			func() error { _, err := ParsePattern(host); return err },
			func() error { _, err := ParsePattern("*." + host); return err },
			func() error { return RefuseNumericHost(host) },
		} {
			err := parse()
			var numeric *NumericHostError
			if !errors.As(err, &numeric) {
				t.Errorf("%q is not refused as a number: %v", host, err)
				break
			}
			if address != "" && numeric.Host == host && numeric.Address != netip.MustParseAddr(address) {
				t.Errorf("%q is answered with %v, want %s", host, numeric.Address, address)
			}
			if address == "" && numeric.Address.IsValid() {
				t.Errorf("%q is answered with %v, which not every system reads", host, numeric.Address)
			}
		}
	}
}

func TestHostReachedThroughNAT64KeepsItsGateway(t *testing.T) {
	host, err := ParseHost("64:ff9b::c000:20a")
	if err != nil || host.String() != "192.0.2.10" || host.DialName() != "64:ff9b::c000:20a" {
		t.Fatalf("host %q dials %q, %v", host, host.DialName(), err)
	}
}

func FuzzParseHost(f *testing.F) {
	for _, seed := range []string{"example.com", "192.0.2.010", "0x7f.1", "[::1]", "64:ff9b::1", "１.２", "bücher.example."} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		host, err := ParseHost(raw)
		if err != nil {
			return
		}
		name := host.String()
		if again, err := ParseHost(name); err != nil || again.String() != name {
			t.Fatalf("ParseHost(%q) = %q, which reads as %q, %v", raw, name, again, err)
		}
		if _, err := netip.ParseAddr(name); err != nil && numericLabel(name[strings.LastIndexByte(name, '.')+1:]) {
			t.Fatalf("ParseHost(%q) accepted the number %q as a name", raw, name)
		}
		if pattern, err := ParsePattern(raw); err != nil || !pattern.Matches(host) {
			t.Fatalf("a rule for %q does not cover it: %v", raw, err)
		}
	})
}
