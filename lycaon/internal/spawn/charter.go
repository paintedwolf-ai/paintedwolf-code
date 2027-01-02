package spawn

import (
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/pkg/api"
)

// MaxTaskCharterRunes bounds the texts of one brief together, as every round of
// its worker reads them again. A planned brief and the brief that a start adds to
// it count apart.
const MaxTaskCharterRunes = 8192

// MaxSharedContextRunes bounds the shared context that goes with one brief.
const MaxSharedContextRunes = 8192

// MaxTaskCharterItems bounds every list on a task charter to the template
// engine's collection limit so an accepted charter always renders whole.
const MaxTaskCharterItems = pongoplain.MaxCollectionItems

func TaskCharterRunes(charter api.WorkerTaskCharter) int {
	total := utf8.RuneCountInString(charter.Goal)
	for _, values := range [][]string{charter.KnownFacts, charter.Constraints, charter.DoneWhen, charter.ContextRefs} {
		for _, value := range values {
			total += utf8.RuneCountInString(value)
		}
	}
	return total
}

// CharterListTooLong reports the first list on charter (or its supplement)
// whose length exceeds MaxTaskCharterItems.
func CharterListTooLong(charter api.WorkerTaskCharter) (field string, count int, exceeded bool) {
	check := func(c api.WorkerTaskCharter) (string, int, bool) {
		for _, list := range []struct {
			name  string
			items []string
		}{
			{"known_facts", c.KnownFacts},
			{"constraints", c.Constraints},
			{"done_when", c.DoneWhen},
			{"context_refs", c.ContextRefs},
		} {
			if len(list.items) > MaxTaskCharterItems {
				return list.name, len(list.items), true
			}
		}
		return "", 0, false
	}
	if name, n, over := check(charter); over {
		return name, n, true
	}
	if charter.Supplement != nil {
		return check(*charter.Supplement)
	}
	return "", 0, false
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
