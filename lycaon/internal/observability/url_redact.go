package observability

import (
	"net/url"
	"strings"

	"github.com/lycaon/lycaon/internal/credentialname"
)

const redactedQueryValue = "REDACTED"

// RedactURLForLog removes user info and redacts sensitive query values.
func RedactURLForLog(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	changed := false
	if u.User != nil {
		u.User = nil
		changed = true
	}
	q := u.Query()
	for key := range q {
		if credentialname.Bundled().Matches(credentialname.URL, key) {
			q.Set(key, redactedQueryValue)
			changed = true
		}
	}
	if !changed {
		return raw
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// RedactQueryForLog redacts sensitive values in a bare query string.
func RedactQueryForLog(rawQuery string) string {
	if strings.TrimSpace(rawQuery) == "" {
		return rawQuery
	}
	q, err := url.ParseQuery(rawQuery)
	changed := false
	for key := range q {
		if credentialname.Bundled().Matches(credentialname.URL, key) {
			q.Set(key, redactedQueryValue)
			changed = true
		}
	}
	// Malformed input returns only the parser's sanitized re-encoding.
	if err == nil && !changed {
		return rawQuery
	}
	return q.Encode()
}
