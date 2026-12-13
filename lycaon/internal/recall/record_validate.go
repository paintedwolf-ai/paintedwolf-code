package recall

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

const (
	// MaxRecordPayloadBytes bounds a record selector payload before dispatch.
	MaxRecordPayloadBytes = 16 * 1024
	// MaxRecordNestingDepth bounds JSON object/array nesting inside record.
	MaxRecordNestingDepth = 8
)

// ErrRecordInvalid reports a record selector, view, or parameter validation failure.
type ErrRecordInvalid struct {
	Field  string
	View   string
	Reason string
}

func (e *ErrRecordInvalid) Error() string {
	if e.Field != "" {
		return fmt.Sprintf("recall record %s: %s", e.Field, e.Reason)
	}
	return "recall record: " + e.Reason
}

// ErrRecordDenied reports an unauthorized record view request (including via help).
type ErrRecordDenied struct {
	View   string
	Reason string
}

func (e *ErrRecordDenied) Error() string {
	return fmt.Sprintf("recall record view %q denied: %s", e.View, e.Reason)
}

// ErrRecordUnavailable reports a registered view whose runtime handler is not bound.
type ErrRecordUnavailable struct {
	View   string
	Reason string
}

func (e *ErrRecordUnavailable) Error() string {
	return fmt.Sprintf("recall record view %q unavailable: %s", e.View, e.Reason)
}

var allowedRecallTopLevelKeys = map[string]struct{}{
	"query":   {},
	"history": {},
	"record":  {},
	"window":  {},
	"widen":   {},
	"limit":   {},
}

// DecodeRawRecallJSON decodes raw recall JSON arguments while rejecting duplicate
// object keys at every nesting level, trailing tokens, and over-budget record payloads.
func DecodeRawRecallJSON(raw []byte) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, &ErrRecordInvalid{Field: "record", Reason: "empty JSON payload"}
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	val, err := decodeUniqueJSONValue(dec)
	if err != nil {
		return nil, err
	}
	if tok, err := dec.Token(); err != io.EOF {
		return nil, &ErrRecordInvalid{Field: "record", Reason: fmt.Sprintf("unexpected trailing JSON token %v", tok)}
	}
	obj, ok := val.(map[string]any)
	if !ok {
		return nil, &ErrRecordInvalid{Field: "record", Reason: "recall arguments must be a JSON object"}
	}
	if _, hasRecord := obj["record"]; hasRecord && len(trimmed) > MaxRecordPayloadBytes {
		return nil, &ErrRecordInvalid{Field: "record", Reason: fmt.Sprintf("record payload exceeds %d bytes", MaxRecordPayloadBytes)}
	}
	return normalizeJSONNumbers(obj).(map[string]any), nil
}

func decodeUniqueJSONValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, &ErrRecordInvalid{Field: "record", Reason: fmt.Sprintf("malformed JSON: %v", err)}
	}
	delim, isDelim := tok.(json.Delim)
	if !isDelim {
		return tok, nil
	}
	switch delim {
	case '{':
		out := make(map[string]any)
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return nil, &ErrRecordInvalid{Field: "record", Reason: fmt.Sprintf("malformed JSON object key: %v", err)}
			}
			key, ok := keyTok.(string)
			if !ok {
				return nil, &ErrRecordInvalid{Field: "record", Reason: "JSON object key must be a string"}
			}
			if _, dup := out[key]; dup {
				return nil, &ErrRecordInvalid{Field: key, Reason: fmt.Sprintf("duplicate JSON field %q", key)}
			}
			val, err := decodeUniqueJSONValue(dec)
			if err != nil {
				return nil, err
			}
			out[key] = val
		}
		if _, err := dec.Token(); err != nil {
			return nil, &ErrRecordInvalid{Field: "record", Reason: fmt.Sprintf("unterminated JSON object: %v", err)}
		}
		return out, nil
	case '[':
		out := make([]any, 0)
		for dec.More() {
			val, err := decodeUniqueJSONValue(dec)
			if err != nil {
				return nil, err
			}
			out = append(out, val)
		}
		if _, err := dec.Token(); err != nil {
			return nil, &ErrRecordInvalid{Field: "record", Reason: fmt.Sprintf("unterminated JSON array: %v", err)}
		}
		return out, nil
	default:
		return nil, &ErrRecordInvalid{Field: "record", Reason: fmt.Sprintf("unexpected JSON delimiter %q", delim)}
	}
}

func normalizeJSONNumbers(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			out[k] = normalizeJSONNumbers(val)
		}
		return out
	case []any:
		out := make([]any, len(tv))
		for i, val := range tv {
			out[i] = normalizeJSONNumbers(val)
		}
		return out
	case json.Number:
		if f, err := tv.Float64(); err == nil {
			return f
		}
		return tv.String()
	default:
		return v
	}
}

// ValidateSelectorExclusivity enforces mutual exclusivity across query, history,
// and record selectors as well as window, widen, and limit compatibility.
func ValidateSelectorExclusivity(args map[string]any) error {
	for key := range args {
		if _, ok := allowedRecallTopLevelKeys[key]; !ok {
			return &ErrRecordInvalid{Field: key, Reason: fmt.Sprintf("unknown recall argument %q", key)}
		}
	}
	_, hasQueryKey := args["query"]
	_, hasHistoryKey := args["history"]
	_, hasRecordKey := args["record"]
	_, hasWindowKey := args["window"]
	_, hasWidenKey := args["widen"]
	_, hasLimitKey := args["limit"]

	if hasRecordKey {
		var mixed []string
		if hasQueryKey {
			mixed = append(mixed, "query")
		}
		if hasHistoryKey {
			mixed = append(mixed, "history")
		}
		if hasWindowKey {
			mixed = append(mixed, "window")
		}
		if hasWidenKey {
			mixed = append(mixed, "widen")
		}
		if hasLimitKey {
			mixed = append(mixed, "limit")
		}
		if len(mixed) > 0 {
			return &ErrRecordInvalid{
				Field:  "record",
				Reason: fmt.Sprintf("record cannot be combined with %s", strings.Join(mixed, ", ")),
			}
		}
		return nil
	}
	if hasHistoryKey {
		if hasQueryKey {
			return &ErrHistoryCoordinates{Field: "history", Reason: "history cannot be combined with query"}
		}
		if hasWidenKey {
			return &ErrHistoryCoordinates{Field: "history", Reason: "history cannot be combined with widen"}
		}
		if hasWindowKey {
			return &ErrWindowInvalid{Field: "window", Reason: "window cannot be combined with history"}
		}
		return nil
	}
	if hasWindowKey {
		q, ok := args["query"].(string)
		if !hasQueryKey || !ok || strings.TrimSpace(q) == "" {
			return &ErrWindowInvalid{Field: "window", Reason: "window requires an evidence query"}
		}
	}
	return nil
}

// ParseAndValidateRecordArgs validates the closed record selector envelope,
// nesting depth (<= 8), and payload size (<= 16 KiB) before view dispatch.
func ParseAndValidateRecordArgs(args map[string]any) (*RecordRequest, error) {
	if err := ValidateSelectorExclusivity(args); err != nil {
		return nil, err
	}
	rawRecord, exists := args["record"]
	if !exists {
		return nil, nil
	}
	recMap, ok := rawRecord.(map[string]any)
	if !ok || recMap == nil {
		return nil, &ErrRecordInvalid{Field: "record", Reason: "record must be a JSON object"}
	}
	for key := range recMap {
		if key != "view" && key != "params" {
			return nil, &ErrRecordInvalid{Field: "record." + key, Reason: fmt.Sprintf("unknown field %q on record", key)}
		}
	}
	rawView, hasView := recMap["view"]
	if !hasView {
		return nil, &ErrRecordInvalid{Field: "record.view", Reason: "view is required"}
	}
	view, ok := rawView.(string)
	if !ok || strings.TrimSpace(view) == "" {
		return nil, &ErrRecordInvalid{Field: "record.view", Reason: "view must be a non-empty string"}
	}
	view = strings.TrimSpace(view)

	var params map[string]any
	if rawParams, hasParams := recMap["params"]; hasParams {
		pm, ok := rawParams.(map[string]any)
		if !ok || pm == nil {
			return nil, &ErrRecordInvalid{Field: "record.params", View: view, Reason: "params must be a JSON object"}
		}
		params = pm
	}

	if err := checkRecordBounds(recMap, view); err != nil {
		return nil, err
	}
	return &RecordRequest{View: view, Params: params}, nil
}

func checkRecordBounds(recMap map[string]any, view string) error {
	if depth := jsonNestingDepth(recMap); depth > MaxRecordNestingDepth {
		return &ErrRecordInvalid{
			Field:  "record",
			View:   view,
			Reason: fmt.Sprintf("record nesting depth %d exceeds maximum of %d", depth, MaxRecordNestingDepth),
		}
	}
	encoded, err := json.Marshal(recMap)
	if err != nil {
		return &ErrRecordInvalid{Field: "record", View: view, Reason: fmt.Sprintf("encode record: %v", err)}
	}
	if len(encoded) > MaxRecordPayloadBytes {
		return &ErrRecordInvalid{
			Field:  "record",
			View:   view,
			Reason: fmt.Sprintf("record payload %d bytes exceeds maximum of %d bytes", len(encoded), MaxRecordPayloadBytes),
		}
	}
	return nil
}

func jsonNestingDepth(v any) int {
	switch tv := v.(type) {
	case map[string]any:
		maxChild := 0
		for _, child := range tv {
			if d := jsonNestingDepth(child); d > maxChild {
				maxChild = d
			}
		}
		return 1 + maxChild
	case []any:
		maxChild := 0
		for _, child := range tv {
			if d := jsonNestingDepth(child); d > maxChild {
				maxChild = d
			}
		}
		return 1 + maxChild
	default:
		return 0
	}
}
