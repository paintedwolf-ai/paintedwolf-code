package website

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// overlayDrift names, for one overlay section, every engine id without a
// usable row and every row for an id the engine does not ship, so one sync run
// lists all the rows a release needs.
func overlayDrift[V any](section string, engineIDs []string, rows map[string]V, usable func(V) bool) error {
	known := make(map[string]bool, len(engineIDs))
	var missing, stale []string
	for _, id := range engineIDs {
		known[id] = true
		if row, ok := rows[id]; !ok || !usable(row) {
			missing = append(missing, id)
		}
	}
	for id := range rows {
		if !known[id] {
			stale = append(stale, id)
		}
	}
	sort.Strings(stale)
	var errs []error
	if len(missing) > 0 {
		errs = append(errs, fmt.Errorf("%s: add rows for %s", section, quoteAll(missing)))
	}
	if len(stale) > 0 {
		errs = append(errs, fmt.Errorf("%s: remove rows for %s", section, quoteAll(stale)))
	}
	return errors.Join(errs...)
}

func quoteAll(ids []string) string {
	quoted := make([]string, len(ids))
	for i, id := range ids {
		quoted[i] = fmt.Sprintf("%q", id)
	}
	return strings.Join(quoted, ", ")
}

func hasDescription(entry SDKOverlayEntry) bool { return strings.TrimSpace(entry.Description) != "" }
