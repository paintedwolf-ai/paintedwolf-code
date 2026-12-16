package recall

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/recall/recallargs"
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
	"save_as": {},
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
func ParseAndValidateRecordArgs(args map[string]any) (*recallargs.RecordRequest, error) {
	if err := ValidateSelectorExclusivity(args); err != nil {
		return nil, err
	}
	rawRecord, exists := args["record"]
	if !exists {
		return nil, nil
	}
	var recMap map[string]any
	var rawRecordBytes int
	switch rv := rawRecord.(type) {
	case map[string]any:
		recMap = rv
	case interface{ RawJSONObject() (map[string]any, int) }:
		recMap, rawRecordBytes = rv.RawJSONObject()
	default:
		return nil, &ErrRecordInvalid{Field: "record", Reason: "record must be a JSON object"}
	}
	if recMap == nil {
		return nil, &ErrRecordInvalid{Field: "record", Reason: "record must be a JSON object"}
	}
	if rawRecordBytes > MaxRecordPayloadBytes {
		return nil, &ErrRecordInvalid{
			Field:  "record",
			Reason: fmt.Sprintf("raw record payload %d bytes exceeds maximum of %d bytes", rawRecordBytes, MaxRecordPayloadBytes),
		}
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
	return &recallargs.RecordRequest{View: view, Params: params}, nil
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
