package providerwire

import (
	"encoding/json"
	"strings"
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
		var rec map[string]any
		switch rv := args["record"].(type) {
		case map[string]any:
			rec = rv
		case RawSizedJSONObject:
			rec = rv.Object
		default:
			t.Fatalf("%s: unexpected record type %T", label, args["record"])
		}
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

func TestProviderwireNumericFormsAndFloatOverflow(t *testing.T) {
	// Precision-losing decimal/exponent tokens and near-integer fractions stay
	// exact json.Number instead of silently rounding to float64 integers.
	preserved := []string{
		"9007199254740993e0",
		"9007199254740993.0",
		"9007199254740992.4",
		"42.00000000000000001",
		"1e-400",
	}
	for _, tok := range preserved {
		t.Run("preserve/"+tok, func(t *testing.T) {
			raw := `{"n":` + tok + `}`
			args, truncated, malformed, outcome := DecodeToolCallArguments(raw, false, true)
			if truncated || malformed || outcome != ToolArgsOutcomeObject {
				t.Fatalf("decode(%s) failed: truncated=%v malformed=%v outcome=%s", raw, truncated, malformed, outcome)
			}
			num, ok := args["n"].(json.Number)
			if !ok || num.String() != tok {
				t.Fatalf("n = %T(%v), want json.Number(%s)", args["n"], args["n"], tok)
			}
		})
	}

	// Float64 overflow remains malformed across both decoders.
	for _, tok := range []string{"1e309", "-1e309"} {
		t.Run("overflow/"+tok, func(t *testing.T) {
			raw := `{"n":` + tok + `}`
			args, truncated, malformed, outcome := DecodeToolCallArguments(raw, false, true)
			if args != nil || truncated || !malformed || outcome != ToolArgsOutcomeMalformed {
				t.Fatalf("DecodeToolCallArguments(%s) = (args=%v, trunc=%v, malf=%v, outcome=%s), want malformed",
					raw, args, truncated, malformed, outcome)
			}
			uArgs, uMalformed := DecodeUniqueJSONObject([]byte(raw))
			if uArgs != nil || !uMalformed {
				t.Fatalf("DecodeUniqueJSONObject(%s) = (args=%v, malf=%v), want malformed", raw, uArgs, uMalformed)
			}
		})
	}

	// Ordinary fractional and safe decimal numbers stay float64 for existing tools.
	args, truncated, malformed, outcome := DecodeToolCallArguments(`{"temp":1.5,"exact":1.0,"small":42}`, false, true)
	if truncated || malformed || outcome != ToolArgsOutcomeObject {
		t.Fatalf("ordinary numbers failed: truncated=%v malformed=%v outcome=%s", truncated, malformed, outcome)
	}
	if args["temp"] != float64(1.5) || args["exact"] != float64(1.0) || args["small"] != float64(42) {
		t.Fatalf("ordinary numbers changed type/value: %#v", args)
	}
}

func TestProviderwireStreamedAssemblyPreservesRawRecordWhitespaceAndEscapes(t *testing.T) {
	const limit = 16 * 1024
	const validRecord = `{"view":"source.history","params":{"mode":"lines","path":"a.go"}}`
	validRaw := `{"record":` + validRecord + `}`
	wsRaw := `{"record":{"view":"source.history","params":{` + strings.Repeat(" ", limit+128) + `"mode":"lines","path":"a.go"}}}`
	escRaw := `{"record":{"view":"source.history","params":{"mode":"lines","path":"` + strings.Repeat(`\u0061`, 3000) + `"}}}`

	for _, tc := range []struct {
		name     string
		raw      string
		wantOver bool
	}{
		{"valid-control", validRaw, false},
		{"oversized-whitespace", wsRaw, true},
		{"oversized-escapes", escRaw, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slot := &StreamTool{ID: "call-" + tc.name, Name: "recall"}
			mid := len(tc.raw) / 2
			slot.Args.WriteString(tc.raw[:mid])
			slot.Args.WriteString(tc.raw[mid:])
			calls := CollectToolCalls(map[int]*StreamTool{0: slot}, false, true)
			if len(calls) != 1 || calls[0].ArgsMalformed {
				t.Fatalf("streamed CollectToolCalls failed: %+v", calls)
			}
			sized, ok := calls[0].Args["record"].(RawSizedJSONObject)
			if !ok {
				t.Fatalf("expected RawSizedJSONObject, got %T", calls[0].Args["record"])
			}
			norm, err := json.Marshal(sized)
			if err != nil {
				t.Fatalf("marshal normalized: %v", err)
			}
			if len(norm) > limit {
				t.Fatalf("normalized len = %d, want <= %d", len(norm), limit)
			}
			if tc.wantOver && sized.RawBytes <= limit {
				t.Fatalf("RawBytes = %d, want > %d", sized.RawBytes, limit)
			}
			if !tc.wantOver && sized.RawBytes != len(validRecord) {
				t.Fatalf("RawBytes = %d, want exact %d", sized.RawBytes, len(validRecord))
			}
		})
	}
}
