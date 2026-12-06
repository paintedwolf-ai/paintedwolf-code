package outboundhttp

import (
	"net/url"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

var percentEscape = regexp.MustCompile(`%([[:xdigit:]]{2})?`)

// parseRecordedURL quotes stray percent signs for evidence only. The request
// and redirect dispatch paths continue to use their normal URL parser.
func parseRecordedURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err == nil || !strings.Contains(raw, "%") {
		return u, err
	}
	safe := percentEscape.ReplaceAllStringFunc(raw, func(match string) string {
		if len(match) == 1 {
			return "%25"
		}
		return match
	})
	return url.Parse(safe)
}

// RecordURL keeps the origin and path. Preserve value-free reference tokens
// in the recorded path while retaining URL escaping for other path bytes.
func RecordURL(raw string) string {
	u, err := parseRecordedURL(raw)
	if err != nil {
		return ""
	}
	out := (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}).String()
	secretmatch.ReplaceReferenceTokens(u.Path, func(id string) string {
		ref := secretmatch.ReferenceToken(id)
		out = strings.ReplaceAll(out, url.PathEscape(ref), ref)
		return ref
	})
	return out
}

func protectedHop(hops []Hop, refused Hop) *RedirectError {
	chain := append([]Hop(nil), hops...)
	chain = append(chain, refused)
	for i := range chain {
		chain[i].URL = RecordURL(chain[i].URL)
		chain[i].Location = RecordURL(chain[i].Location)
	}
	return &RedirectError{ProtectedLocation: true, Reason: "redirect location contains protected request data", Hops: chain}
}

// RecordMethod returns the supported verb for request evidence.
func RecordMethod(raw string) string {
	method := strings.ToUpper(strings.TrimSpace(raw))
	if method == "" {
		return "GET"
	}
	if methodAllowed(method) {
		return method
	}
	return "unknown"
}
