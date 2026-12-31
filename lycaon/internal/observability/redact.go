package observability

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/credentialname"
	"github.com/lycaon/lycaon/internal/hostmarker"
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

const lineSpan = `([1-9][0-9]{0,6})(?:-([1-9][0-9]{0,6}))?`

var (
	// citedLines is a host-written location: a path with its lines, in brackets, that
	// names its record or holds a folder.
	citedLines = regexp.MustCompile(`\[(?:` + hostmarker.EvidenceHandlePattern + ` [^\s\[\]:=]+|[^\s\[\]:=]+/[^\s\[\]:=]+):` + lineSpan + `\]`)
	// linkedLines is the same location as a link. Its label and destination must agree.
	linkedLines = regexp.MustCompile(`\[([^\s\[\]:=]+):` + lineSpan + `\]\(([^\s()#:=]+)#L([0-9]+)(?:-L([0-9]+))?\)`)
)

// citedLineStarts finds where the line numbers of host-written locations begin, so a
// file named after a credential does not lose its lines as if they were the value.
func citedLineStarts(s string) map[int]bool {
	starts := map[int]bool{}
	group := func(loc []int, n int) string {
		if loc[2*n] < 0 {
			return ""
		}
		return s[loc[2*n]:loc[2*n+1]]
	}
	for _, loc := range citedLines.FindAllStringSubmatchIndex(s, -1) {
		if ascendingLines(group(loc, 1), group(loc, 2)) {
			starts[loc[2]] = true
		}
	}
	for _, loc := range linkedLines.FindAllStringSubmatchIndex(s, -1) {
		start, end := group(loc, 2), group(loc, 3)
		if ascendingLines(start, end) && start == group(loc, 5) && end == group(loc, 6) &&
			strings.ReplaceAll(group(loc, 1), `\`, "") == group(loc, 4) {
			starts[loc[4]] = true
		}
	}
	return starts
}

// ascendingLines reports whether the numbers can be a line or a range of lines.
func ascendingLines(start, end string) bool {
	first, _ := strconv.Atoi(start)
	last, _ := strconv.Atoi(end)
	return end == "" || first < last
}

// Scan names independently so a boolean switch cannot consume the next flag.
func redactNamedValues(s string, pattern *regexp.Regexp) string {
	var out strings.Builder
	offset := 0
	var locations map[int]bool
	for _, loc := range pattern.FindAllStringSubmatchIndex(s, -1) {
		if loc[0] < offset || !captureCredential(s[loc[2]:loc[3]]) {
			continue
		}
		if locations == nil {
			locations = citedLineStarts(s)
		}
		if locations[loc[1]] {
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
	return runeclamp.Clamp(id, shortSessionIDBytes)
}
