package tooloutput

import (
	"encoding/json"
	"maps"

	"github.com/lycaon/lycaon/pkg/literaljson"
)

// PageContract declares a contiguous, offset-addressed host result collection.
// Compaction may shorten its prefix but cannot skip entries within it.
type PageContract struct {
	Collection string `json:"collection"`
	Revision   string `json:"revision"`
}

func fitPageJSON(original map[string]any, prefix, suffix string, fits func(string) bool) (string, bool, bool) {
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
	view := func(count int) (string, bool) {
		for _, textBytes := range []int{1024, 256, 64, 0} {
			projected := maps.Clone(original)
			rows := make([]any, count)
			for i := range rows {
				if item, ok := page[i].(map[string]any); ok {
					rows[i] = budgetObject(item, 2, textBytes, 0)
				} else {
					rows[i] = page[i]
				}
			}
			projected[key] = rows
			projected["wire_compacted"] = true
			if count < len(page) {
				projected["next_offset"] = start + int64(count)
				projected["truncated"] = true
			}
			raw, err := literaljson.Marshal(projected)
			if err != nil {
				return "", false
			}
			if out := prefix + string(raw) + suffix; fits(out) {
				return out, true
			}
		}
		return "", false
	}
	if len(page) == 0 {
		return "", false, true
	}
	if out, ok := view(len(page)); ok {
		return out, true, true
	}
	// A singleton keeps its identity even when its descriptive body needs a
	// spill. Entries only add bytes, so the longest prefix is found by halving.
	best := ""
	for low, high := 1, len(page)-1; low <= high; {
		count := low + (high-low)/2
		if out, ok := view(count); ok {
			best, low = out, count+1
		} else {
			high = count - 1
		}
	}
	return best, best != "", true
}
