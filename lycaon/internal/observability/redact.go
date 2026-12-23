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
	bearerTokenRE   = regexp.MustCompile(`(?i)(Bearer\s+)[A-Za-z0-9\-._~+/]+=*`)
	pemBlockRE      = regexp.MustCompile(`-----BEGIN [A-Z ]+-----[\s\S]*?-----END [A-Z ]+-----`)
	fieldFragmentRE = regexp.MustCompile("(?i)" + fieldCredentialFragments())
	assignmentRE    = regexp.MustCompile(`([\pL\pN_.-]+)[^\S\r\n]*[=:][^\S\r\n]*`)
	flagRE          = regexp.MustCompile(`--([\pL\pN_.-]+)(?:=|[ \t]+)`)
	namedValueRE    = regexp.MustCompile(`^(?:"(?:\\.|[^"\\\r\n])*"|'(?:\\.|[^'\\\r\n])*'|\S+)`)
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

const redacted = "[REDACTED]"

func captureCredential(name string) bool {
	return fieldFragmentRE.MatchString(name) || credentialname.Bundled().Matches(credentialname.Field, name)
}

// Scan names independently so a boolean switch cannot consume the next flag.
func redactNamedValues(s string, pattern *regexp.Regexp) string {
	var out strings.Builder
	offset := 0
	for _, loc := range pattern.FindAllStringSubmatchIndex(s, -1) {
		if loc[0] < offset || !captureCredential(s[loc[2]:loc[3]]) {
			continue
		}
		value := namedValueRE.FindString(s[loc[1]:])
		if value == "" {
			continue
		}
		out.WriteString(s[offset:loc[1]])
		out.WriteString(redacted)
		offset = loc[1] + len(value)
	}
	if offset == 0 {
		return s
	}
	out.WriteString(s[offset:])
	return out.String()
}

// RedactString strips bearer tokens, PEM blocks, and common secret patterns from text.
func RedactString(s string) string {
	if s == "" {
		return s
	}
	s = bearerTokenRE.ReplaceAllString(s, "${1}"+redacted)
	s = pemBlockRE.ReplaceAllString(s, redacted)
	s = redactNamedValues(s, flagRE)
	return redactNamedValues(s, assignmentRE)
}

// ShortSessionID truncates UUID session IDs in logs to reduce capability leakage.
func ShortSessionID(id string) string {
	id = strings.TrimSpace(id)
	return runeclamp.ClampBytes(id, shortSessionIDBytes)
}
