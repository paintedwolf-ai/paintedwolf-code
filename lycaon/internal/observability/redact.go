package observability

import (
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/internal/credentialname"
	"github.com/lycaon/lycaon/internal/runeclamp"
)

// shortSessionIDBytes bounds a session id in a log line.
const shortSessionIDBytes = 8

var (
	bearerTokenRE = regexp.MustCompile(`(?i)(Bearer\s+)[A-Za-z0-9\-._~+/]+=*`)
	pemBlockRE    = regexp.MustCompile(`-----BEGIN [A-Z ]+-----[\s\S]*?-----END [A-Z ]+-----`)
	secretEnvRE   = buildSecretAssignmentRE()
	boundedEnvRE  = regexp.MustCompile(`([\pL\pN_.-]+)([^\S\r\n]*[=:][^\S\r\n]*)\S+`)
	boundedFlagRE = regexp.MustCompile(`--([\pL\pN_.-]+)(=|[ \t]+)` + flagValuePattern)
	secretFlagRE  = buildSecretFlagRE()
)

// Accept joined, underscored and dashed fragments in diagnostic names.
func fieldCredentialFragments() string {
	names := credentialname.Bundled().Names(credentialname.Fragment)
	alts := make([]string, 0, len(names))
	for _, name := range names {
		alts = append(alts, strings.ReplaceAll(regexp.QuoteMeta(name), "_", "[_-]?"))
	}
	return strings.Join(alts, "|")
}

// buildSecretAssignmentRE matches named values in diagnostic text.
func buildSecretAssignmentRE() *regexp.Regexp {
	// Horizontal whitespace prevents a missing value from consuming the next line.
	horizontal := `[^\S\r\n]*`
	return regexp.MustCompile(`(?i)((?:` + fieldCredentialFragments() + `)` + horizontal + `[=:]` + horizontal + `)\S+`)
}

const flagValuePattern = `(?:"[^"]*"|'[^']*'|[^\s]+)`

// buildSecretFlagRE matches secret-bearing long options.
func buildSecretFlagRE() *regexp.Regexp {
	// Use ASCII spacing so a missing value cannot consume the next line.
	return regexp.MustCompile(`(?i)((?:--)[a-z0-9_-]*(?:` + fieldCredentialFragments() + `)[a-z0-9_-]*(?:=|[ \t]+))` + flagValuePattern)
}

const redacted = "[REDACTED]"

// Preserve ordinary words when a credential requires a name boundary.
func redactNamedValues(s string, pattern *regexp.Regexp, replacement string) string {
	return pattern.ReplaceAllStringFunc(s, func(match string) string {
		parts := pattern.FindStringSubmatchIndex(match)
		if !credentialname.Bundled().Matches(credentialname.Field, match[parts[2]:parts[3]]) {
			return match
		}
		return match[:parts[5]] + replacement
	})
}

// RedactString strips bearer tokens, PEM blocks, and common secret patterns from text.
func RedactString(s string) string {
	if s == "" {
		return s
	}
	s = bearerTokenRE.ReplaceAllString(s, "${1}"+redacted)
	s = pemBlockRE.ReplaceAllString(s, redacted)
	s = secretFlagRE.ReplaceAllString(s, "${1}"+redacted)
	s = secretEnvRE.ReplaceAllString(s, "${1}"+redacted)
	s = redactNamedValues(s, boundedFlagRE, redacted)
	s = redactNamedValues(s, boundedEnvRE, redacted)
	return s
}

// ShortSessionID truncates UUID session IDs in logs to reduce capability leakage.
func ShortSessionID(id string) string {
	id = strings.TrimSpace(id)
	return runeclamp.ClampBytes(id, shortSessionIDBytes)
}
