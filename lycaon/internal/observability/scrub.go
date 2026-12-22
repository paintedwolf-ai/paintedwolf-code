package observability

import (
	"encoding/json"
	"strings"

	"github.com/lycaon/lycaon/internal/credentialname"
)

// secretValueMapNames retain map keys while redacting every leaf value.
var secretValueMapNames = map[string]bool{
	"env":     true,
	"headers": true,
}

// ScrubValue redacts fields and embedded patterns in a decoded value tree.
func ScrubValue(v any) any {
	return scrubValue(v, func(name string) bool {
		return credentialname.Bundled().Matches(credentialname.Field, name)
	}, RedactString)
}

func scrubValue(v any, sensitive func(string) bool, text func(string) string) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, inner := range val {
			if sensitive(k) {
				out[k] = redacted
				continue
			}
			if secretValueMapNames[strings.ToLower(strings.TrimSpace(k))] {
				out[k] = redactValueLeaves(inner)
				continue
			}
			out[k] = scrubValue(inner, sensitive, text)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, inner := range val {
			out[i] = scrubValue(inner, sensitive, text)
		}
		return out
	case string:
		return text(val)
	default:
		return val
	}
}

// ScrubDeclaredCredentialJSON redacts every leaf while retaining object keys.
func ScrubDeclaredCredentialJSON(raw []byte) []byte {
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return []byte(redacted)
	}
	scrubbed, err := json.Marshal(redactEveryLeaf(decoded))
	if err != nil {
		return []byte(redacted)
	}
	return scrubbed
}

// redactEveryLeaf replaces every scalar with the redaction marker.
func redactEveryLeaf(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, inner := range val {
			out[k] = redactEveryLeaf(inner)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, inner := range val {
			out[i] = redactEveryLeaf(inner)
		}
		return out
	case nil:
		return nil
	default:
		return redacted
	}
}

func redactValueLeaves(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, inner := range val {
			out[k] = redactValueLeaves(inner)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, inner := range val {
			out[i] = redactValueLeaves(inner)
		}
		return out
	case string:
		return redacted
	default:
		return val
	}
}

// ScrubJSON preserves document shape and scrubs invalid input as text.
func ScrubJSON(raw []byte) []byte {
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return []byte(RedactString(string(raw)))
	}
	scrubbed, err := json.Marshal(ScrubValue(decoded))
	if err != nil {
		return []byte(RedactString(string(raw)))
	}
	return scrubbed
}
