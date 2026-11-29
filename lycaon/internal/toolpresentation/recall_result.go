package toolpresentation

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/tools/surveyjson"
)

// RecallProjection carries the visible parts of a recorded or search recall.
type RecallProjection struct {
	Metadata []byte
	Sources  []string
	Snippets []string
	Suffix   string
}

// ProjectRecall decodes the source bodies and emits only visible metadata.
func ProjectRecall(content string) (RecallProjection, bool) {
	prefix, body, suffix, ok := hostmarker.SplitToolJSONBody(content)
	if !ok || prefix != "" {
		return RecallProjection{}, false
	}
	var metadata map[string]json.RawMessage
	if json.Unmarshal([]byte(body), &metadata) != nil {
		return RecallProjection{}, false
	}
	var sources, snippets []string
	if raw, exists := metadata["history"]; exists {
		var history map[string]json.RawMessage
		if json.Unmarshal(raw, &history) != nil {
			return RecallProjection{}, false
		}
		var format string
		var recorded bool
		if json.Unmarshal(history["format"], &format) != nil || (format != "text" && format != "record") || json.Unmarshal(history["recorded"], &recorded) != nil || !recorded {
			return RecallProjection{}, false
		}
		var entries []map[string]json.RawMessage
		if json.Unmarshal(history["entries"], &entries) != nil || len(entries) == 0 {
			return RecallProjection{}, false
		}
		for _, entry := range entries {
			var text string
			if json.Unmarshal(entry["content"], &text) != nil {
				return RecallProjection{}, false
			}
			sources = append(sources, text)
			entry["body_part"] = json.RawMessage(strconv.Itoa(len(sources)))
			delete(entry, "content")
		}
		encoded, err := surveyjson.Marshal(entries)
		if err != nil {
			return RecallProjection{}, false
		}
		history["entries"] = encoded
		if encoded, err = surveyjson.Marshal(history); err != nil {
			return RecallProjection{}, false
		}
		metadata["history"] = encoded
	} else {
		var hits []map[string]json.RawMessage
		if json.Unmarshal(metadata["hits"], &hits) != nil {
			return RecallProjection{}, false
		}
		for _, hit := range hits {
			delete(hit, "hit_id")
			if snippet := hit["snippet"]; len(snippet) >= 2 && snippet[0] == '"' {
				snippets = append(snippets, string(snippet[1:len(snippet)-1]))
			}
			raw, exists := hit["body"]
			if !exists {
				continue
			}
			var lines []string
			if json.Unmarshal(raw, &lines) != nil {
				return RecallProjection{}, false
			}
			if len(lines) == 0 {
				continue
			}
			sources = append(sources, strings.Join(lines, "\n"))
			hit["body_part"] = json.RawMessage(strconv.Itoa(len(sources)))
			delete(hit, "body")
		}
		encoded, err := surveyjson.Marshal(hits)
		if err != nil {
			return RecallProjection{}, false
		}
		metadata["hits"] = encoded
	}
	encoded, err := surveyjson.Marshal(metadata)
	if err != nil {
		return RecallProjection{}, false
	}
	return RecallProjection{Metadata: encoded, Sources: sources, Snippets: snippets, Suffix: suffix}, true
}
