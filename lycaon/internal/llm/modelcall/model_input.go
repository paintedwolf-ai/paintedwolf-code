package modelcall

import (
	"crypto/sha256"
	"encoding/json"
)

// ModelInputKind names what one serialized segment of a provider request carries.
type ModelInputKind string

const (
	ModelInputTools   ModelInputKind = "tools"
	ModelInputSystem  ModelInputKind = "system"
	ModelInputMessage ModelInputKind = "message"
)

// ModelInputSegment is one element of the model input as an adapter serialized
// it, with transport key order and moving cache markers normalized away at
// exact dialect grammar paths. Text lives only as long as the capture of one request.
type ModelInputSegment struct {
	Kind   ModelInputKind
	Digest [sha256.Size]byte
	Text   []byte
}

// modelInputFields lists model input in the order providers consume it. Fields
// outside this list are transport controls and never count as input.
var modelInputFields = []struct {
	key  string
	kind ModelInputKind
}{
	{"tools", ModelInputTools},
	{"toolConfig", ModelInputTools},
	{"system", ModelInputSystem},
	{"instructions", ModelInputSystem},
	{"systemInstruction", ModelInputSystem},
	{"messages", ModelInputMessage},
	{"input", ModelInputMessage},
	{"contents", ModelInputMessage},
}

// modelInputSegmentsForDialect parses a serialized provider request body into
// canonical model-input segments using exact dialect grammar paths.
func modelInputSegmentsForDialect(body []byte, dialect WireDialect) []ModelInputSegment {
	var wire map[string]json.RawMessage
	if json.Unmarshal(body, &wire) != nil {
		return nil
	}
	return modelInputSegments(wire, dialect)
}

func modelInputSegments(wire map[string]json.RawMessage, dialect WireDialect) []ModelInputSegment {
	var out []ModelInputSegment
	for _, field := range modelInputFields {
		raw, ok := wire[field.key]
		if !ok {
			continue
		}
		elements := fieldElements(field.key, raw)
		for _, element := range elements {
			text, keep := normalizedModelInputForPath(element, dialect, field.key)
			if !keep {
				continue
			}
			out = append(out, ModelInputSegment{Kind: field.kind, Digest: sha256.Sum256(text), Text: text})
		}
	}
	return out
}

func fieldElements(fieldKey string, raw json.RawMessage) []json.RawMessage {
	if fieldKey == "toolConfig" {
		var cfg struct {
			Tools []json.RawMessage `json:"tools"`
		}
		if json.Unmarshal(raw, &cfg) == nil && len(cfg.Tools) > 0 {
			return cfg.Tools
		}
		return nil
	}
	var elements []json.RawMessage
	if json.Unmarshal(raw, &elements) != nil {
		return []json.RawMessage{raw}
	}
	return elements
}

// ModelInput returns the latest dispatch's serialized model input.
func (c *RequestControlCapture) ModelInput() []ModelInputSegment {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.input
}
