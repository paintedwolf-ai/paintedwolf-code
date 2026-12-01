package migrations

import "slices"

// RegisteredRetirements returns a copy of the registered retirements by step ID.
func RegisteredRetirements() map[string][]Retirement {
	out := make(map[string][]Retirement, len(retirements))
	for step, items := range retirements {
		out[step] = slices.Clone(items)
	}
	return out
}

// ShippedProgressRows projects the frozen migration parser's captured rows.
func ShippedProgressRows(sessionID, runID, content string) [][]any {
	items := parseShippedChecklistItems(content)
	if len(items) == 0 {
		return [][]any{{sessionID, runID, int64(-1), "", ""}}
	}
	rows := make([][]any, len(items))
	for i, item := range items {
		rows[i] = []any{sessionID, runID, int64(i), item.state, item.label}
	}
	return rows
}
