package toolvocabtest

import (
	"encoding/json"
	"fmt"

	"github.com/lycaon/lycaon/internal/hostsyntax/hostsyntaxtest"
	"github.com/lycaon/lycaon/internal/tools"
)

// ParsedCallIssues lists what schema rejects in call: argument paths it does
// not declare, values of the wrong type or outside an enum, and, for a call
// that is not partial, any failure of the whole call once each placeholder
// holds a value its slot accepts.
func ParsedCallIssues(schema map[string]any, call hostsyntaxtest.ParsedCall) []string {
	args := make(map[string]any, len(call.Args))
	for k, v := range call.Args {
		args[k] = claimValue(v)
	}
	var out []string
	for k, v := range args {
		for _, issue := range validateValueAtPath(call.Tool, schema, k, v, 0) {
			out = append(out, issue.Reason)
		}
	}
	if len(out) > 0 || call.Partial {
		return out
	}
	if err := tools.ValidateToolArgs(schema, materializeCallArgs(schema, args)); err != nil {
		out = append(out, fmt.Sprintf("complete call fails %s schema: %v", call.Tool, err))
	}
	return out
}

// claimValue converts parsed call values to the forms the claim validators read.
func claimValue(v any) any {
	switch typed := v.(type) {
	case hostsyntaxtest.Placeholder:
		return placeholderValue{raw: "<" + string(typed) + ">"}
	case json.Number:
		if n, err := typed.Int64(); err == nil {
			return n
		}
		f, _ := typed.Float64()
		return f
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, child := range typed {
			out[k] = claimValue(child)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, child := range typed {
			out[i] = claimValue(child)
		}
		return out
	default:
		return v
	}
}
