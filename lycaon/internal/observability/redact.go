package observability

import (
	"regexp"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/credentialname"
	"github.com/lycaon/lycaon/internal/runeclamp"
)

// shortSessionIDBytes bounds a session id in a log line.
const shortSessionIDBytes = 8

var (
	bearerTokenRE = regexp.MustCompile(`(?i)(Bearer\s+)[A-Za-z0-9\-._~+/]+=*`)
	pemBlockRE    = regexp.MustCompile(`-----BEGIN [A-Z ]+-----[\s\S]*?-----END [A-Z ]+-----`)
	secretEnvRE   = sync.OnceValue(buildSecretAssignmentRE)
	secretFlagRE  = sync.OnceValue(buildSecretFlagRE)
)

// redactEverythingRE stands in for a pattern the credential-name catalog could
// not supply: it keeps nothing of the text.
var redactEverythingRE = regexp.MustCompile(`(?s)()(.+)`)

// credentialNameAlternation is a regexp alternation over the catalog's
// contains entries, accepting joined, underscored and dashed spellings. Free
// text has no field boundary, so only names matched by containment apply.
func credentialNameAlternation() (string, bool) {
	catalog, err := credentialname.Bundled()
	if err != nil {
		return "", false
	}
	names := catalog.Names(credentialname.MatchContains)
	alts := make([]string, 0, len(names))
	for _, name := range names {
		alts = append(alts, strings.ReplaceAll(regexp.QuoteMeta(name), "_", "[_-]?"))
	}
	return strings.Join(alts, "|"), true
}

// buildSecretAssignmentRE matches named values in diagnostic text.
func buildSecretAssignmentRE() *regexp.Regexp {
	alts, ok := credentialNameAlternation()
	if !ok {
		return redactEverythingRE
	}
	// Horizontal whitespace prevents a missing value from consuming the next line.
	horizontal := `[^\S\r\n]*`
	return regexp.MustCompile(`(?i)((?:` + alts + `)` + horizontal + `[=:]` + horizontal + `)\S+`)
}

// buildSecretFlagRE matches secret-bearing long options.
func buildSecretFlagRE() *regexp.Regexp {
	alts, ok := credentialNameAlternation()
	if !ok {
		return redactEverythingRE
	}
	// Use ASCII spacing so a missing value cannot consume the next line.
	value := `(?:"[^"]*"|'[^']*'|[^\s]+)`
	return regexp.MustCompile(`(?i)((?:--)[a-z0-9_-]*(?:` + alts + `)[a-z0-9_-]*(?:=|[ \t]+))` + value)
}

const redacted = "[REDACTED]"

// RedactString strips bearer tokens, PEM blocks, and common secret patterns from text.
func RedactString(s string) string {
	if s == "" {
		return s
	}
	s = bearerTokenRE.ReplaceAllString(s, "${1}"+redacted)
	s = pemBlockRE.ReplaceAllString(s, redacted)
	s = secretFlagRE().ReplaceAllString(s, "${1}"+redacted)
	s = secretEnvRE().ReplaceAllString(s, "${1}"+redacted)
	return s
}

// ShortSessionID truncates UUID session IDs in logs to reduce capability leakage.
func ShortSessionID(id string) string {
	id = strings.TrimSpace(id)
	return runeclamp.ClampBytes(id, shortSessionIDBytes)
}
