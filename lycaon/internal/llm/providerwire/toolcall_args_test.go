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

func TestProviderwirePreservesInt64Above2Pow53StreamedAndNonStreamed(t *testing.T) {
	const raw = `{"record":{"view":"worker.history","params":{"worker":"scout","before":9007199254740993,"before_round":9007199254740995,"limit":10}}}`

	checkArgs := func(label string, args map[string]any) {
		t.Helper()
		rec := args["record"].(map[string]any)
		params := rec["params"].(map[string]any)
		if got, ok := params["before"].(json.Number); !ok || got.String() != "9007199254740993" {
			t.Fatalf("%s: before = %T(%v), want json.Number(9007199254740993)", label, params["before"], params["before"])
		}
		if got, ok := params["before_round"].(json.Number); !ok || got.String() != "9007199254740995" {
			t.Fatalf("%s: before_round = %T(%v), want json.Number(9007199254740995)", label, params["before_round"], params["before_round"])
		}
		if got, ok := params["limit"].(float64); !ok || got != 10 {
			t.Fatalf("%s: ordinary limit = %T(%v), want float64(10)", label, params["limit"], params["limit"])
		}
	}

	// 1. Non-streamed DecodeToolCallArguments.
	args, truncated, malformed, outcome := DecodeToolCallArguments(raw, false, true)
	if truncated || malformed || outcome != ToolArgsOutcomeObject {
		t.Fatalf("non-streamed decode failed: truncated=%v malformed=%v outcome=%s", truncated, malformed, outcome)
	}
	checkArgs("non-streamed", args)

	// 2. Non-streamed DecodeUniqueJSONObject (used by Anthropic/Vertex/Ollama/Bedrock).
	uArgs, uMalformed := DecodeUniqueJSONObject([]byte(raw))
	if uMalformed || uArgs == nil {
		t.Fatalf("DecodeUniqueJSONObject failed: malformed=%v args=%v", uMalformed, uArgs)
	}
	checkArgs("DecodeUniqueJSONObject", uArgs)

	// 3. Streamed CollectToolCalls with chunk split inside the 64-bit integer.
	slot := &StreamTool{ID: "call-1", Name: "recall"}
	slot.Args.WriteString(raw[:75])
	slot.Args.WriteString(raw[75:])
	calls := CollectToolCalls(map[int]*StreamTool{0: slot}, false, true)
	if len(calls) != 1 || calls[0].ArgsMalformed || calls[0].ArgsTruncated {
		t.Fatalf("streamed CollectToolCalls failed: %+v", calls)
	}
	checkArgs("streamed", calls[0].Args)

	// 4. Trailing tokens are rejected cleanly.
	_, _, trailingMalformed, _ := DecodeToolCallArguments(`{"a":1} trailing`, false, true)
	if !trailingMalformed {
		t.Fatal("DecodeToolCallArguments accepted trailing tokens")
	}
}
