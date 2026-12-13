package httpaction

import (
	"regexp"
	"sort"
)

// cookieReference lets a request echo a cookie it may not read, as a
// double-submit CSRF token requires. The host places the value, so it reaches
// the wire without entering the tool arguments or the transcript.
var cookieReference = regexp.MustCompile(`\{\{cookie:([^{}:]+)\}\}`)

// hasCookieReference reports whether any field carries a reference.
func hasCookieReference(req outboundRequest) bool {
	if cookieReference.Match(req.body) {
		return true
	}
	for _, header := range req.headers {
		if cookieReference.MatchString(header.Value) {
			return true
		}
	}
	return false
}

func sortedUnique(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
