package pricing

import (
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/providerkind"
)

// dateSuffix matches a trailing YYYYMMDD release stamp for fallback lookups.
var dateSuffix = regexp.MustCompile(`-20\d{6}$`)

// RateKind canonicalizes transports that share billing: a kind that declares
// rate_kind bills at that kind's rates.
func RateKind(kind string) string {
	kind = strings.TrimSpace(kind)
	if spec, ok := providerkind.Lookup(kind); ok && spec.RateKind != "" {
		return spec.RateKind
	}
	return kind
}

// NormalizeRateModelID removes the transport prefixes the rate kind declares
// from a machine ID.
func NormalizeRateModelID(kind, id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	spec, _ := providerkind.Lookup(RateKind(kind))
	if spec.RateIDPublisherSegment {
		if i := strings.IndexByte(id, '/'); i > 0 && i < len(id)-1 {
			id = id[i+1:]
		}
	}
	for _, prefix := range spec.RateIDPrefixes {
		if rest, ok := strings.CutPrefix(id, prefix); ok {
			id = rest
			break
		}
	}
	return id
}

// RateLookupCandidates returns ordered exact, variant-free, and date-free IDs.
func RateLookupCandidates(kind, id string) []string {
	canonical := NormalizeRateModelID(kind, id)
	out := make([]string, 0, 3)
	add := func(s string) {
		if s == "" {
			return
		}
		for _, seen := range out {
			if seen == s {
				return
			}
		}
		out = append(out, s)
	}
	add(canonical)
	base := canonical
	if i := strings.IndexByte(base, ':'); i > 0 {
		base = base[:i]
		add(base)
	}
	add(dateSuffix.ReplaceAllString(base, ""))
	return out
}
