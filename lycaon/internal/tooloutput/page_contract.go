package tooloutput

import (
	"encoding/json"
	"maps"
)

// PageContract declares a contiguous, offset-addressed host result collection.
// Compaction may shorten its prefix but cannot skip entries within it.
type PageContract struct {
	Collection string `json:"collection"`
	Revision   string `json:"revision"`
}

func fitPageJSON(original map[string]any, prefix, suffix string, maxBytes int) (string, bool, bool) {
	raw, declared := original["page_contract"]
	if !declared {
		return "", false, false
	}
	contract, ok := raw.(map[string]any)
	if !ok {
		return "", false, true
	}
	key, _ := contract["collection"].(string)
	revision, _ := contract["revision"].(string)
	page, ok := original[key].([]any)
	offset, offsetOK := original["offset"].(json.Number)
	start, err := offset.Int64()
	if !ok || !offsetOK || err != nil || start < 0 || revision == "" {
		return "", false, true
	}
	// Rows are budgeted from their own top level, one below the page.
	widest, longest := 2, 0
	for _, row := range page {
		if item, ok := row.(map[string]any); ok {
			window, text := budgetExtent(item, 0)
			widest, longest = max(widest, window), max(longest, text)
		}
	}
	// A singleton keeps its identity even when its descriptive body needs a spill.
	for count := len(page); count >= 1; count-- {
		out, fitted := fillRoom(maxBytes-len(prefix)-len(suffix), []int{2}, widest, longest, func(window, textBytes int) map[string]any {
			projected := maps.Clone(original)
			rows := make([]any, count)
			for i := range rows {
				if item, ok := page[i].(map[string]any); ok {
					rows[i] = budgetObject(item, window, textBytes, 0)
				} else {
					rows[i] = page[i]
				}
			}
			projected[key] = rows
			if count < len(page) {
				projected["next_offset"] = start + int64(count)
				projected["truncated"] = true
			}
			return projected
		})
		if fitted {
			return prefix + out + suffix, true, true
		}
	}
	return "", false, true
}
