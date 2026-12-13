package providerwire

import (
	"encoding/json"
	"testing"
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

func TestDecodeToolCallArgumentsRejectsDuplicateKeysGlobally(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"non-recall top-level duplicate", `{"path":"a.go","path":"b.go"}`},
		{"non-recall nested duplicate", `{"command":"cat","env":{"A":"1","A":"2"}}`},
		{"non-recall array-nested duplicate", `{"items":[{"id":1,"id":2}]}`},
		{"recall record duplicate", `{"record":{"view":"source.history","params":{"mode":"lines","mode":"diff"}}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args, truncated, malformed, outcome := DecodeToolCallArguments(tc.raw, false, true)
			if args != nil || truncated || !malformed || outcome != ToolArgsOutcomeMalformed {
				t.Fatalf("DecodeToolCallArguments(%s) = (args=%v, truncated=%v, malformed=%v, outcome=%s), want malformed",
					tc.raw, args, truncated, malformed, outcome)
			}
			uArgs, uMalformed := DecodeUniqueJSONObject([]byte(tc.raw))
			if uArgs != nil || !uMalformed {
				t.Fatalf("DecodeUniqueJSONObject(%s) = (args=%v, malformed=%v), want malformed", tc.raw, uArgs, uMalformed)
			}
		})
	}

	// Valid non-recall and recall objects still decode cleanly.
	args, truncated, malformed, outcome := DecodeToolCallArguments(`{"path":"a.go","content":"ok"}`, false, true)
	if truncated || malformed || outcome != ToolArgsOutcomeObject || args["path"] != "a.go" {
		t.Fatalf("valid non-recall args rejected: args=%v truncated=%v malformed=%v outcome=%s", args, truncated, malformed, outcome)
	}
}
