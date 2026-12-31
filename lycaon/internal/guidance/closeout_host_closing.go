package guidance

import (
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
)

// HostClosingMarkdown is what the host says when a turn ended with no answer to
// deliver. It reports state and claims no finding.
func HostClosingMarkdown(cause string, ev evidence.Ledger, progress string) string {
	return HostClosingMarkdownKnown(cause, ev, true, progress)
}

// HostClosingMarkdownKnown formats the host closing message, omitting the
// empty-read claim when evidence lookup failed.
func HostClosingMarkdownKnown(cause string, ev evidence.Ledger, evidenceKnown bool, progress string) string {
	var b strings.Builder
	b.WriteString("This turn ended without a final answer, because " + strings.TrimSpace(cause) + ". Nothing below is a finding.")
	if evidenceKnown {
		if paths := FormatOffenderReport(evidence.ObservedPathsSorted(ev)); paths.Count > 0 {
			b.WriteString("\n\nRead before it ended (" + paths.Sample + ").")
		} else {
			b.WriteString("\n\nNo file was read before it ended.")
		}
	} else {
		b.WriteString("\n\nFiles read before it ended could not be looked up.")
	}
	if progress = strings.TrimSpace(progress); progress != "" {
		b.WriteString("\n\nChecklist as it stood:\n\n" + progress)
	}
	b.WriteString("\n\nAsk me to continue and I will pick up from here.")
	return b.String()
}
