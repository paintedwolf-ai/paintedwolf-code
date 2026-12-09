package secretmatch

import (
	"net/url"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/internal/credentialname"
)

// urlText finds URLs of any scheme written in free text (RFC 3986 scheme syntax).
var urlText = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>]+`)

// RedactURLCredentials removes the userinfo and the values of parameters the
// credential-name catalog declares from every URL in text, and counts the
// redactions. An unreadable catalog redacts the whole text.
func RedactURLCredentials(text string) (string, int) {
	names, err := credentialname.Bundled()
	if err != nil {
		return RedactedMarker, 1
	}
	total := 0
	out := urlText.ReplaceAllStringFunc(text, func(raw string) string {
		screened, n := redactURLCredentials(raw, names)
		total += n
		return screened
	})
	return out, total
}

func redactURLCredentials(raw string, names credentialname.Catalog) (string, int) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return raw, 0
	}
	redactions := 0
	hadUser := u.User != nil
	if hadUser {
		redactions++
		u.User = nil
	}

	if u.RawQuery != "" {
		parts := strings.Split(u.RawQuery, "&")
		for i, part := range parts {
			k, v, hasEq := strings.Cut(part, "=")
			if !hasEq || v == "" || v == RedactedMarker {
				continue
			}
			// A name that does not decode cannot be matched, so it is treated as a credential.
			name, err := url.QueryUnescape(k)
			if err != nil || names.Matches(name) {
				parts[i] = k + "=" + RedactedMarker
				redactions++
			}
		}
		u.RawQuery = strings.Join(parts, "&")
	}

	if redactions == 0 {
		return raw, 0
	}
	res := u.String()
	if hadUser {
		if idx := strings.Index(res, "://"); idx >= 0 {
			res = res[:idx+3] + RedactedMarker + "@" + res[idx+3:]
		}
	}
	return res, redactions
}
