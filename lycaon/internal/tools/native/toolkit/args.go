// Package toolkit provides shared argument parsing, survey envelopes, and path guards.
package toolkit

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// BoundedInt is the effective value of an integer tool argument after defaults
// and min/max caps have been applied.
type BoundedInt struct {
	Effective int
	Requested *int // set when the caller supplied the key
	Clamped   bool // true when Requested was outside [min, max]
}

// BoundedIntArg reads an integer tool argument with bounds. JSON numbers arrive as
// float64; tests may pass int literals directly.
func BoundedIntArg(args map[string]any, key string, defaultVal, min, max int) BoundedInt {
	var requested *int
	effective := defaultVal
	switch raw := args[key].(type) {
	case float64:
		v := int(raw)
		requested = &v
		effective = v
	case int:
		requested = &raw
		effective = raw
	case int64:
		v := int(raw)
		requested = &v
		effective = v
	}
	clamped := false
	if requested != nil {
		if effective < min {
			effective = min
			clamped = true
		}
		if effective > max {
			effective = max
			clamped = true
		}
	}
	return BoundedInt{Effective: effective, Requested: requested, Clamped: clamped}
}

// ClampIntArg is BoundedIntArg for callers that only need the effective value.
func ClampIntArg(args map[string]any, key string, defaultVal, min, max int) int {
	return BoundedIntArg(args, key, defaultVal, min, max).Effective
}

// StringArg reads a string tool argument. It is empty when the key is absent or
// not a JSON string.
func StringArg(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return s
}

// BoolArg reads a boolean tool argument, falling back to defaultVal when the key
// is absent or not a JSON boolean.
func BoolArg(args map[string]any, key string, defaultVal bool) bool {
	if v, ok := args[key].(bool); ok {
		return v
	}
	return defaultVal
}

// MissingArg is the fail-closed last line when a catalog schema should have
// rejected the call before the subsystem owner ran.
func MissingArg(key string) error {
	return toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
		"reason": fmt.Sprintf("missing %q argument", key),
		"field":  key,
	})
}

// PathEscapeReject is the shared rejection for a tool argument that resolves
// outside every attached root.
func PathEscapeReject(path string) error {
	return &toolrejection.ToolReject{
		Code: policycode.SurveyPathEscape,
		Data: map[string]any{"path": strings.TrimSpace(path)},
	}
}
