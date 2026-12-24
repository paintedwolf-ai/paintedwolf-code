package hostscope

import (
	"errors"
	"strings"

	"golang.org/x/net/idna"

	"github.com/lycaon/lycaon/pkg/pathglob"
)

// wildcards are the characters that begin a match in pathglob.
const wildcards = "*?["

type patternKind int

const (
	matchNothing patternKind = iota
	matchEverything
	matchHost
	matchDomain
	matchGlob
)

// Pattern is the hosts a rule or approval covers, in the spelling of Host. Only
// ParsePattern produces one; the zero value covers nothing.
type Pattern struct {
	kind patternKind
	text string
}

// ParsePattern reads `*`, a host, a domain with its subdomains (`*.example.com`
// or `.example.com`), or a host with wildcards inside.
func ParsePattern(raw string) (Pattern, error) {
	pattern := strings.TrimSpace(raw)
	if pattern == "*" {
		return Pattern{kind: matchEverything, text: pattern}, nil
	}
	domain, wide := strings.CutPrefix(pattern, "*.")
	if !wide {
		domain, wide = strings.CutPrefix(pattern, ".")
	}
	if !strings.HasPrefix(domain, "[") && strings.ContainsAny(domain, wildcards) {
		return globPattern(pattern)
	}
	host, err := ParseHost(domain)
	if err != nil {
		return Pattern{}, err
	}
	if wide {
		return Pattern{kind: matchDomain, text: host.name}, nil
	}
	return Pattern{kind: matchHost, text: host.name}, nil
}

// globPattern spells the labels without wildcards as ParseHost would.
func globPattern(pattern string) (Pattern, error) {
	labels := strings.Split(strings.TrimSuffix(pattern, "."), ".")
	for i, label := range labels {
		if strings.ContainsAny(label, wildcards) {
			labels[i] = strings.ToLower(label)
			continue
		}
		ascii, err := idna.Lookup.ToASCII(label)
		if err != nil {
			return Pattern{}, errors.New("invalid host pattern")
		}
		labels[i] = strings.ToLower(ascii)
	}
	return Pattern{kind: matchGlob, text: strings.Join(labels, ".")}, nil
}

// Matches reports whether the pattern covers host.
func (p Pattern) Matches(host Host) bool {
	if host.IsZero() {
		return false
	}
	switch p.kind {
	case matchEverything:
		return true
	case matchHost:
		return host.name == p.text
	case matchDomain:
		return host.name == p.text || strings.HasSuffix(host.name, "."+p.text)
	case matchGlob:
		return pathglob.Match(p.text, host.name)
	case matchNothing:
	}
	return false
}

// String returns the pattern in its shared spelling.
func (p Pattern) String() string {
	if p.kind == matchDomain {
		return "*." + p.text
	}
	return p.text
}
