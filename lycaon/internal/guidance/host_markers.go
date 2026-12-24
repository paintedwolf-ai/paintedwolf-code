package guidance

import (
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
)

// Markers the host writes into blocks it composed; matching one reads back
// machine state. Markers that internal/evidence or Den also read live in
// internal/hostmarker.
const (
	markerToolFeedback = hostmarker.GuidanceBlockOpen + "Tool feedback"
	markerSpecPosture  = hostmarker.GuidanceBlockOpen + "Spec posture"
	markerRequiredNext = hostmarker.GuidanceBlockOpen + "REQUIRED NEXT"
	markerRejected     = hostmarker.Rejected
	codeLinePrefix     = hostmarker.CodeLine
)

// MarkerSecretReceipt heads the line a seam writes after a redacted send.
// The enricher reads it back and replaces it with the registered hint copy,
// so the agent-facing teaching has one spelling in the registry.
const MarkerSecretReceipt = "[lycaon secret-receipt]"

// FormatSecretReceiptMarker composes the seam-side marker line.
func FormatSecretReceiptMarker(token string, count int) string {
	return "\n" + MarkerSecretReceipt + " token=" + token + " count=" + strconv.Itoa(count)
}

// ParseSecretReceiptMarker reads a marker line back.
func ParseSecretReceiptMarker(line string) (token string, count int, ok bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(line), MarkerSecretReceipt)
	if !found {
		return "", 0, false
	}
	for _, field := range strings.Fields(rest) {
		if v, isToken := strings.CutPrefix(field, "token="); isToken {
			token = v
		}
		if v, isCount := strings.CutPrefix(field, "count="); isCount {
			count, _ = strconv.Atoi(v)
		}
	}
	return token, count, token != ""
}

// MarkerPeriodHint heads the line web_search writes when a query carried a
// bare past-year token and no window was declared. The enricher replaces it
// with the registered hint, so the teaching has one spelling in the registry.
const MarkerPeriodHint = "[lycaon period-hint]"

// FormatPeriodHintMarker composes the seam-side marker line.
func FormatPeriodHintMarker(year string) string {
	return "\n" + MarkerPeriodHint + " year=" + year
}

// ParsePeriodHintMarker reads a marker line back.
func ParsePeriodHintMarker(line string) (year string, ok bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(line), MarkerPeriodHint)
	if !found {
		return "", false
	}
	for _, field := range strings.Fields(rest) {
		if v, isYear := strings.CutPrefix(field, "year="); isYear {
			year = v
		}
	}
	return year, year != ""
}

// Worker charter markers — the rows carrying a leg's scope and assignment.
// Prompt assembly reads them back to pin those rows through the context fit.
const (
	MarkerWorkerTaskPreamble   = "<!-- lycaon-worker-task-preamble:v1 -->"
	MarkerWorkerTaskAssignment = "<!-- lycaon-worker-task-assignment:v1 -->"
)

// CarriesWorkerCharter reports whether content carries a leg's scope or assignment.
func CarriesWorkerCharter(content string) bool {
	return strings.Contains(content, MarkerWorkerTaskPreamble) ||
		strings.Contains(content, MarkerWorkerTaskAssignment)
}
