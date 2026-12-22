package spawn

import (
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

// CharterRows maps a worker task charter (and its optional coordinator
// supplement) into template rows for partials/worker-charter.md.
func CharterRows(charter api.WorkerTaskCharter) []map[string]any {
	if charter.Goal == "" && charter.Supplement == nil {
		return nil
	}
	row := func(c api.WorkerTaskCharter, supplement bool) map[string]any {
		return map[string]any{
			"goal":           c.Goal,
			"known_facts":    c.KnownFacts,
			"constraints":    c.Constraints,
			"done_when":      c.DoneWhen,
			"context_refs":   c.ContextRefs,
			"shared_context": c.SharedContext,
			"supplement":     supplement,
		}
	}
	rows := []map[string]any{row(charter, false)}
	if charter.Supplement != nil && charter.Supplement.Goal != "" {
		rows = append(rows, row(*charter.Supplement, true))
	}
	return rows
}
