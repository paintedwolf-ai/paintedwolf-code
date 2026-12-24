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
	fit := func(window, textBytes int) (string, bool) {
		projected := budgetObject(original, window, textBytes, 0)
		projected["wire_compacted"] = true
		raw, err := literaljson.Marshal(projected)
		out := prefix + string(raw) + suffix
		return out, err == nil && len(out) <= maxBytes
	}
	for _, textBytes := range []int{wireTextStep, 256, 64, 0} {
		for _, window := range []int{40, 20, 10, 5, 2, 1, 0} {
			out, ok := fit(window, textBytes)
			if !ok {
				continue
			}
			// The room that the lists leave belongs to the texts.
			for textBytes >= wireTextStep && textBytes < maxBytes {
				textBytes += wireTextStep
				if longer, ok := fit(window, textBytes); ok {
					out = longer
				}
			}
			return out, true
		}
	}
	return content, false
}

// wireTextStep is the length at which texts give way before lists do.
const wireTextStep = 1024

// budgetObject keeps window items from each end of the arrays at depth,
// halving the window at every level below. A deep tree then gives way before
// the top-level lists that carry a result's outcome.
func budgetObject(original map[string]any, window, textBytes, depth int) map[string]any {
	out := make(map[string]any, len(original))
	for key, value := range original {
		out[key] = value
	}
	keep := window >> min(depth, 31)
	for key, value := range original {
		switch v := value.(type) {
		case []any:
			if key == "wire_spill_paths" {
				continue
			}
			kept := v
			if len(v) > keep*2 {
				kept = append(append([]any{}, v[:keep]...), v[len(v)-keep:]...)
				if _, exists := out[key+"_total"]; !exists {
					out[key+"_total"] = len(v)
				}
				out[key+"_truncated"] = true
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
				out[key] = ""
				if textBytes > 0 {
					out[key] = runeclamp.ClampBytesMiddle(v, textBytes)
				}
				out[key+"_truncated"] = true
				if _, exists := out[key+"_bytes"]; !exists {
					out[key+"_bytes"] = len(v)
				}
			}
		}
	}
	return out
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
