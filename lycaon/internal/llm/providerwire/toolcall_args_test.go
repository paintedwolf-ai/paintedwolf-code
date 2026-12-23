package providerwire

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/observability"
)

func TestWireToolArgsNilIsEmptyObject(t *testing.T) {
	got := ToolArgs(nil)
	if got == nil || len(got) != 0 {
		t.Fatalf("got %#v", got)
	}
}

func TestToolCallArgumentsJSONNilIsObject(t *testing.T) {
	if got := ToolCallArgumentsJSON(nil); got != "{}" {
		t.Fatalf("got %q want {}", got)
	}
}

func TestToolCallArgumentsJSONPreservesKeys(t *testing.T) {
	var got map[string]any
	if err := json.Unmarshal([]byte(ToolCallArgumentsJSON(map[string]any{"path": "a.txt"})), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["path"] != "a.txt" {
		t.Fatalf("got %#v", got)
	}
}

func TestDecodeToolCallArgumentsDistinguishesWireOutcomes(t *testing.T) {
	cases := []struct {
		name         string
		raw          string
		lengthCapped bool
		done         bool
		wantOutcome  string
		wantTrunc    bool
		wantMal      bool
		wantNilArgs  bool
	}{
		{"absent", "", false, true, observability.ToolArgsOutcomeAbsent, false, false, true},
		{"whitespace_truncated", "   ", true, false, observability.ToolArgsOutcomeTruncated, true, false, true},
		{"whitespace_done_malformed", "   ", false, true, observability.ToolArgsOutcomeMalformed, false, true, true},
		{"whitespace_streaming_partial", "   ", false, false, observability.ToolArgsOutcomePartial, false, false, true},
		{"null_done", "null", false, true, observability.ToolArgsOutcomeNull, false, true, true},
		{"null_streaming", "null", false, false, observability.ToolArgsOutcomeNull, false, false, true},
		{"invalid_truncated", `{"a":`, true, false, observability.ToolArgsOutcomeTruncated, true, false, true},
		{"invalid_done_malformed", `{"a":`, false, true, observability.ToolArgsOutcomeMalformed, false, true, true},
		{"invalid_streaming_partial", `{"a":`, false, false, observability.ToolArgsOutcomePartial, false, false, true},
		{"empty_object", "{}", false, true, observability.ToolArgsOutcomeEmptyObject, false, false, false},
		{"object", `{"path":"a.txt"}`, false, true, observability.ToolArgsOutcomeObject, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args, truncated, malformed, outcome := DecodeToolCallArguments(tc.raw, tc.lengthCapped, tc.done)
			if outcome != tc.wantOutcome || truncated != tc.wantTrunc || malformed != tc.wantMal || (args == nil) != tc.wantNilArgs {
				t.Fatalf("DecodeToolCallArguments(%q, cap=%v, done=%v) = (args=%#v, trunc=%v, mal=%v, outcome=%q), want (nil=%v, trunc=%v, mal=%v, outcome=%q)",
					tc.raw, tc.lengthCapped, tc.done, args, truncated, malformed, outcome, tc.wantNilArgs, tc.wantTrunc, tc.wantMal, tc.wantOutcome)
			}
		})
	}
}
