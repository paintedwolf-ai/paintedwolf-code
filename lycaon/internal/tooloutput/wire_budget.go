package tooloutput

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// FitWireJSON bounds the model view without changing outcome, identity, or pagination scalars.
func FitWireJSON(content string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(content) <= maxBytes {
		return content, false
	}
	prefix, body, suffix, ok := hostmarker.SplitToolJSONBody(content)
	if !ok {
		return content, false
	}
	var original map[string]any
	decoder := json.NewDecoder(strings.NewReader(body))
	decoder.UseNumber()
	if decoder.Decode(&original) != nil {
		return content, false
	}
	if out, fitted, declared := fitPageJSON(original, prefix, suffix, maxBytes); declared {
		if fitted {
			return out, true
		}
		return content, false
	}
	widest, longest := budgetExtent(original, 0)
	out, ok := fillRoom(maxBytes-len(prefix)-len(suffix), []int{1, 0}, widest, longest, func(window, textBytes int) map[string]any {
		return budgetObject(original, window, textBytes, 0)
	})
	if !ok {
		return content, false
	}
	return prefix + out + suffix, true
}

// fillRoom returns the fullest projection that fits in room bytes. The list
// window comes from narrow, its choices in order, and grows up to widest while
// every text keeps the largest floor that fits. The texts then share what is
// left: one limit holds for all of them, so a short text stays whole and its
// share goes to the longer ones.
func fillRoom(room int, narrow []int, widest, longest int, project func(window, textBytes int) map[string]any) (string, bool) {
	best := ""
	fits := func(window, textBytes int) bool {
		projected := project(window, textBytes)
		projected["wire_compacted"] = true
		raw, err := literaljson.Marshal(projected)
		if err != nil || len(raw) > room {
			return false
		}
		best = string(raw)
		return true
	}
	for _, window := range narrow {
		for _, textBytes := range []int{1024, 256, 64, 0} {
			if !fits(window, textBytes) {
				continue
			}
			window = largestFitting(window, widest, func(window int) bool { return fits(window, textBytes) })
			largestFitting(textBytes, min(longest, room), func(textBytes int) bool { return fits(window, textBytes) })
			return best, true
		}
	}
	return "", false
}

// largestFitting searches upward from low, which fits, to high.
func largestFitting(low, high int, fits func(int) bool) int {
	for low < high {
		middle := low + (high-low+1)/2
		if fits(middle) {
			low = middle
		} else {
			high = middle - 1
		}
	}
	return low
}

// budgetExtent returns the window that keeps every list whole and the length
// of the longest text that budgetObject may shorten.
func budgetExtent(object map[string]any, depth int) (window, text int) {
	for key, value := range object {
		switch v := value.(type) {
		case []any:
			window = max(window, (len(v)+1)/2<<min(depth, 31))
			for _, item := range v {
				if nested, ok := item.(map[string]any); ok {
					w, t := budgetExtent(nested, depth+1)
					window, text = max(window, w), max(text, t)
				}
			}
		case map[string]any:
			w, t := budgetExtent(v, depth+1)
			window, text = max(window, w), max(text, t)
		case string:
			if isBodyField(key) {
				text = max(text, len(v))
			}
		}
	}
	return window, text
}

// budgetObject keeps window items from each end of the arrays at depth,
// halving the window at every level below. A deep tree then gives way before
// the top-level lists that carry a result's outcome.
func budgetObject(original map[string]any, window, textBytes, depth int) map[string]any {
	out := make(map[string]any, len(original))
	for key, value := range original {
		out[key] = value
	}
	keep := window >> min(depth, 31)
	cuts := map[string]map[string]any{}
	for key, value := range original {
		switch v := value.(type) {
		case []any:
			if key == "wire_spill_paths" {
				continue
			}
			kept := v
			if len(v) > keep*2 {
				kept = append(append([]any{}, v[:keep]...), v[len(v)-keep:]...)
				markShortened(out, key, "_total", len(v))
				out[key+"_shown"] = len(kept)
			}
			items := make([]any, 0, len(kept))
			for _, item := range kept {
				if object, ok := item.(map[string]any); ok {
					item = budgetObject(object, window, textBytes, depth+1)
				}
				items = append(items, item)
			}
			out[key] = items
		case map[string]any:
			out[key] = budgetObject(v, window, textBytes, depth+1)
		case string:
			if isBodyField(key) && len(v) > textBytes {
				shortened, facts := shortenText(original, key, v, textBytes)
				if setShortened(out, key, v, shortened) {
					cuts[key] = facts
				}
			}
		}
	}
	stateWindows(out, cuts)
	return out
}

// shortenText keeps the start and the end of text. facts is what the output
// window beside a command's stream then says.
func shortenText(object map[string]any, key, text string, maxBytes int) (shortened string, facts map[string]any) {
	if stream, ok := streamWindow(object, key); ok {
		return shortenStream(text, stream, maxBytes)
	}
	return runeclamp.FitBytesMiddle(text, maxBytes), nil
}

// setShortened puts the shortened form of text under key, unless saying so
// would take more room than the cut gives back.
func setShortened(out map[string]any, key, text, shortened string) bool {
	marks := 0
	if _, marked := out[key+"_truncated"]; !marked {
		marks = len(fmt.Sprintf(`,"%[1]s_truncated":true,"%[1]s_bytes":%[2]d`, key, len(text)))
	}
	if len(text)-len(shortened) <= marks {
		return false
	}
	out[key] = shortened
	markShortened(out, key, "_bytes", len(text))
	return true
}

// markShortened marks a value as shortened and states its size from before. A
// value that came in shortened without a size has an original nobody here
// knows, so its size stays unsaid.
func markShortened(out map[string]any, key, size string, original int) {
	_, known := out[key+size]
	if shortened, _ := out[key+"_truncated"].(bool); !known && !shortened {
		out[key+size] = original
	}
	out[key+"_truncated"] = true
}

func isBodyField(key string) bool {
	return slices.Contains(wireBodyFields(), key)
}

var wireBodyFields = sync.OnceValue(func() []string {
	fields, err := loadWireBodyFields(config.ReadEmbedded)
	if err != nil {
		panic(err)
	}
	return fields
})

// loadWireBodyFields reads the declared body fields, refusing an empty,
// repeated or budget-marker name and an empty list.
func loadWireBodyFields(read func(config.Rel) ([]byte, error)) ([]string, error) {
	raw, err := read(config.WireBodyFields)
	if err != nil {
		return nil, err
	}
	var doc struct {
		BodyFields []string `yaml:"body_fields"`
	}
	if err := config.DecodeYAML(raw, &doc); err != nil {
		return nil, fmt.Errorf("wire body fields: %w", err)
	}
	for i, field := range doc.BodyFields {
		if field == "" || slices.Contains(doc.BodyFields[:i], field) || field == "wire_compacted" || field == "page_contract" {
			return nil, fmt.Errorf("wire body fields: %q is empty, repeated or reserved", field)
		}
	}
	if len(doc.BodyFields) == 0 {
		return nil, fmt.Errorf("wire body fields: none declared")
	}
	return doc.BodyFields, nil
}
