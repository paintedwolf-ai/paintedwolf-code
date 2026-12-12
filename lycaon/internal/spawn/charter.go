package spawn

import (
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/pkg/api"
)

// MaxTaskCharterRunes bounds the assignment retained from plan through dispatch.
const MaxTaskCharterRunes = 4096

func TaskCharterRunes(charter api.WorkerTaskCharter) int {
	total := utf8.RuneCountInString(charter.Goal)
	for _, values := range [][]string{charter.KnownFacts, charter.Constraints, charter.DoneWhen, charter.ContextRefs} {
		for _, value := range values {
			total += utf8.RuneCountInString(value)
		}
	}
	return total
}

// FormatCharter is the text of a worker's task charter: every prompt and
// frame that shows a charter shows this rendering of it.
func FormatCharter(charter api.WorkerTaskCharter) string {
	var out strings.Builder
	out.WriteString("Goal:\n")
	out.WriteString(charter.Goal)
	for _, section := range []struct {
		title string
		items []string
	}{
		{title: "Known facts", items: charter.KnownFacts},
		{title: "Constraints", items: charter.Constraints},
		{title: "Done when", items: charter.DoneWhen},
		{title: "Context references", items: charter.ContextRefs},
	} {
		if len(section.items) == 0 {
			continue
		}
		out.WriteString("\n\n")
		out.WriteString(section.title)
		out.WriteString(":\n- ")
		out.WriteString(strings.Join(section.items, "\n- "))
	}
	if charter.SharedContext != "" {
		out.WriteString("\n\nShared context:\n" + charter.SharedContext)
	}
	return out.String()
}
