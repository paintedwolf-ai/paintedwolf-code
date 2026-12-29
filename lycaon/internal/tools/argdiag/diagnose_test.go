package argdiag_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools"
)

// verdictCallSchema is a closed call shape with a nested object member, the
// structure a review phase publishes for submit_verdict.
func verdictCallSchema() map[string]any {
	str := map[string]any{"type": "string", "minLength": 1}
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []any{"verdict"},
		"properties": map[string]any{
			"cited_evidence": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
			"verdict": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []any{"verdict", "claims", "coverage", "set_asides", "threat_model"},
				"properties": map[string]any{
					"verdict": map[string]any{"type": "string", "enum": []any{"CLAIMED"}},
					"claims": map[string]any{"type": "array", "items": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"required":             []any{"id", "statement"},
						"properties":           map[string]any{"id": str, "statement": str},
					}},
					"coverage": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"required":             []any{"revision", "assessments"},
						"properties": map[string]any{
							"revision":    str,
							"assessments": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
						},
					},
					"set_asides":   map[string]any{"type": "array"},
					"threat_model": str,
				},
			},
		},
	}
}

// unclosedCoverageText writes coverage without its closing brace, so the
// members after it are read into coverage and the outer object never closes.
func unclosedCoverageText(claims int) string {
	parts := make([]string, claims)
	for i := range parts {
		parts[i] = fmt.Sprintf(`{"id": "c%d", "statement": "Same-user processes can read the token file and call every protected route."}`, i)
	}
	return `{"claims": [` + strings.Join(parts, ", ") + `], "coverage": {"assessments": [], "revision": "r1", ` +
		`"set_asides": [], "threat_model": "Local agent on loopback.", "verdict": "CLAIMED"}`
}

func assertMisplaced(t *testing.T, data map[string]any, fields []string, found, belongs string) {
	t.Helper()
	got, _ := data["misplaced_fields"].([]string)
	if !slices.Equal(got, fields) || data["found_under"] != found || data["belongs_under"] != belongs {
		t.Fatalf("misplaced = %v under %q → %q, want %v under %q → %q",
			got, data["found_under"], data["belongs_under"], fields, found, belongs)
	}
}

func rejectArgs(t *testing.T, schema, args map[string]any) map[string]any {
	t.Helper()
	reject := tools.ValidateCallArguments("submit_verdict", args, schema, tools.ToolContext{})
	if reject == nil || reject.Code != policycode.ToolArgsInvalid {
		t.Fatalf("expected TOOL_ARGS_INVALID, got %#v", reject)
	}
	if reject.Data["argument_schema_tool"] != "submit_verdict" {
		t.Fatalf("schema diagnostic lost its validator identity: %#v", reject.Data)
	}
	return reject.Data
}

func TestJSONTextPreservesExactLargeIntegersAndLongDecimals(t *testing.T) {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []any{"payload"},
		"properties": map[string]any{
			"payload": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []any{"id", "ratio"},
				"properties": map[string]any{
					"id":    map[string]any{"type": "integer"},
					"ratio": map[string]any{"type": "number"},
				},
			},
		},
	}

	const (
		largeInt    = "9007199254740993"
		longDecimal = "0.12345678901234567890123456789"
	)

	for _, tc := range []struct {
		name string
		text string
	}{
		{
			name: "complete_json_text",
			text: fmt.Sprintf(`{"id": %s, "ratio": %s}`, largeInt, longDecimal),
		},
		{
			name: "broken_unclosed_json_text",
			text: fmt.Sprintf(`{"id": %s, "ratio": %s`, largeInt, longDecimal),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reject := tools.ValidateCallArguments("numeric_tool", map[string]any{"payload": tc.text}, schema, tools.ToolContext{})
			if reject == nil || reject.Code != policycode.ToolArgsInvalid {
				t.Fatalf("expected TOOL_ARGS_INVALID, got %#v", reject)
			}
			gotJSON, _ := reject.Data["replacement_args_json"].(string)
			if gotJSON == "" {
				t.Fatalf("expected validated replacement_args_json, got empty (data=%#v)", reject.Data)
			}
			if !strings.Contains(gotJSON, largeInt) {
				t.Fatalf("replacement_args_json corrupted large integer %s: %s", largeInt, gotJSON)
			}
			if !strings.Contains(gotJSON, longDecimal) {
				t.Fatalf("replacement_args_json corrupted long decimal %s: %s", longDecimal, gotJSON)
			}
			// Re-validate the replacement map directly through the schema validator.
			replacement, _ := reject.Data["replacement_args"].(map[string]any)
			if recheck := tools.ValidateCallArguments("numeric_tool", replacement, schema, tools.ToolContext{}); recheck != nil {
				t.Fatalf("schema check rejected replacement_args with json.Number: %#v", recheck)
			}
		})
	}
}

func TestJSONTextRefusesOutOfRangeNumbersWithoutPanic(t *testing.T) {
	boundedNumber := map[string]any{
		"type":    "number",
		"minimum": -100.0,
		"maximum": 100.0,
	}
	objectSchema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []any{"payload"},
		"properties": map[string]any{
			"payload": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []any{"n"},
				"properties": map[string]any{
					"n": boundedNumber,
				},
			},
		},
	}
	listSchema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []any{"payload"},
		"properties": map[string]any{
			"payload": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []any{"values"},
				"properties": map[string]any{
					"values": map[string]any{
						"type":  "array",
						"items": boundedNumber,
					},
				},
			},
		},
	}

	type testCase struct {
		name   string
		schema map[string]any
		text   string
		num    string
	}
	cases := []testCase{
		{name: "complete_1e2000000", schema: objectSchema, text: `{"n": 1e2000000}`, num: "1e2000000"},
		{name: "broken_1e2000000", schema: objectSchema, text: `{"n": 1e2000000`, num: "1e2000000"},
		{name: "complete_neg_1e2000000", schema: objectSchema, text: `{"n": -1e2000000}`, num: "-1e2000000"},
		{name: "broken_neg_1e2000000", schema: objectSchema, text: `{"n": -1e2000000`, num: "-1e2000000"},
		{name: "complete_1e400", schema: objectSchema, text: `{"n": 1e400}`, num: "1e400"},
		{name: "broken_1e400", schema: objectSchema, text: `{"n": 1e400`, num: "1e400"},
		{name: "list_complete_1e2000000", schema: listSchema, text: `{"values": [1e2000000]}`, num: "1e2000000"},
		{name: "list_broken_1e2000000", schema: listSchema, text: `{"values": [1e2000000`, num: "1e2000000"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reject := tools.ValidateCallArguments("bounded_numeric_tool", map[string]any{"payload": tc.text}, tc.schema, tools.ToolContext{})
			if reject == nil || reject.Code != policycode.ToolArgsInvalid {
				t.Fatalf("expected TOOL_ARGS_INVALID, got %#v", reject)
			}
			if gotJSON, _ := reject.Data["replacement_args_json"].(string); strings.Contains(gotJSON, tc.num) {
				t.Fatalf("replacement_args_json unexpectedly contained out-of-range number %s: %s", tc.num, gotJSON)
			}
			if rep, hasReplacement := reject.Data["replacement_args"]; hasReplacement {
				raw, err := json.Marshal(rep)
				if err != nil {
					t.Fatalf("marshal replacement_args: %v", err)
				}
				if strings.Contains(string(raw), tc.num) {
					t.Fatalf("replacement_args unexpectedly contained out-of-range number %s: %s", tc.num, string(raw))
				}
			}
		})
	}
}

func TestDiagnoseMalformedJSONTextNamesTheUnclosedObject(t *testing.T) {
	data := rejectArgs(t, verdictCallSchema(), map[string]any{"verdict": unclosedCoverageText(1)})

	if data["field"] != "verdict" || data["json_malformed"] != true || data["expected_type"] != "object" {
		t.Fatalf("field = %v json_malformed = %v expected_type = %v", data["field"], data["json_malformed"], data["expected_type"])
	}
	if open, _ := data["json_open_paths"].([]string); !slices.Equal(open, []string{"verdict"}) {
		t.Fatalf("json_open_paths = %v, want [verdict]", open)
	}
	assertMisplaced(t, data, []string{"set_asides", "threat_model", "verdict"}, "verdict.coverage", "verdict")
	if data["close_before"] != "set_asides" {
		t.Fatalf("close_before = %v, want set_asides", data["close_before"])
	}

	rep, _ := data["replacement_args"].(map[string]any)
	verdict, _ := rep["verdict"].(map[string]any)
	coverage, _ := verdict["coverage"].(map[string]any)
	if verdict["verdict"] != "CLAIMED" || verdict["threat_model"] == nil || len(coverage) != 2 {
		t.Fatalf("replacement verdict = %#v", verdict)
	}
	if tools.ValidateToolArgs(verdictCallSchema(), rep) != nil {
		t.Fatal("replacement_args does not validate")
	}
}

func TestDiagnoseMalformedTextPositionIsOneBased(t *testing.T) {
	data := rejectArgs(t, verdictCallSchema(), map[string]any{"verdict": `{"claims": [}`})
	if data["json_unexpected_token_at"] != 13 {
		t.Fatalf("json_unexpected_token_at = %v, want 13", data["json_unexpected_token_at"])
	}
}

func TestDiagnoseLargeMalformedTextOmitsReplacement(t *testing.T) {
	data := rejectArgs(t, verdictCallSchema(), map[string]any{"verdict": unclosedCoverageText(40)})
	if _, ok := data["replacement_args_json"]; ok {
		t.Fatal("a repair larger than the echo bound was offered")
	}
	assertMisplaced(t, data, []string{"set_asides", "threat_model", "verdict"}, "verdict.coverage", "verdict")
}

func TestDiagnoseNativeMemberOneLevelTooDeep(t *testing.T) {
	args := map[string]any{"verdict": map[string]any{
		"verdict":    "CLAIMED",
		"claims":     []any{},
		"set_asides": []any{},
		"coverage":   map[string]any{"revision": "r1", "assessments": []any{}, "threat_model": "Local agent."},
	}}
	data := rejectArgs(t, verdictCallSchema(), args)
	assertMisplaced(t, data, []string{"threat_model"}, "verdict.coverage", "verdict")
	if data["field"] != "verdict.coverage.threat_model" {
		t.Fatalf("field = %v", data["field"])
	}
	if _, ok := data["close_before"]; ok {
		t.Fatal("close_before needs document order, which native arguments lack")
	}
	rep, _ := data["replacement_args"].(map[string]any)
	if rep == nil || tools.ValidateToolArgs(verdictCallSchema(), rep) != nil {
		t.Fatalf("replacement_args = %#v", rep)
	}
}

func TestDiagnoseEncodedTextAtDepth(t *testing.T) {
	args := map[string]any{"verdict": map[string]any{
		"verdict": "CLAIMED", "claims": []any{}, "set_asides": []any{}, "threat_model": "Local agent.",
		"coverage": `{"revision": "r1", "assessments": []}`,
	}}
	data := rejectArgs(t, verdictCallSchema(), args)
	if data["json_encoded"] != true || data["field"] != "verdict.coverage" {
		t.Fatalf("json_encoded = %v field = %v", data["json_encoded"], data["field"])
	}
	if rep, _ := data["replacement_args"].(map[string]any); rep == nil {
		t.Fatal("encoded text was not repaired")
	}
}

func TestDiagnoseAmbiguousDestinationIsNotRelocated(t *testing.T) {
	child := func() map[string]any {
		return map[string]any{"type": "object", "additionalProperties": false,
			"properties": map[string]any{"limit": map[string]any{"type": "integer"}}}
	}
	schema := map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
		"read": child(), "write": child(),
	}}
	data := rejectArgs(t, schema, map[string]any{"limit": 3})
	if _, ok := data["misplaced_fields"]; ok {
		t.Fatalf("relocated to one of two equal destinations: %v", data["belongs_under"])
	}
}

func TestDiagnoseOpenObjectsAreNotFlagged(t *testing.T) {
	schema := map[string]any{"type": "object", "additionalProperties": false, "required": []any{"x"},
		"properties": map[string]any{
			"x":    map[string]any{"type": "string"},
			"meta": map[string]any{"type": "object", "additionalProperties": true, "properties": map[string]any{}},
		}}
	data := rejectArgs(t, schema, map[string]any{"meta": map[string]any{"x": "free"}})
	if _, ok := data["misplaced_fields"]; ok {
		t.Fatal("a member of an open object was treated as misplaced")
	}
}

func TestDiagnoseReplacementEchoIsIndentedJSON(t *testing.T) {
	data := rejectArgs(t, verdictCallSchema(), map[string]any{"verdict": unclosedCoverageText(1)})
	raw, _ := data["replacement_args_json"].(string)
	var back map[string]any
	if err := json.Unmarshal([]byte(raw), &back); err != nil || !strings.Contains(raw, "\n  ") {
		t.Fatalf("replacement_args_json = %q (%v)", raw, err)
	}
}

func TestDiagnoseMembersWrittenAfterTheValueClosed(t *testing.T) {
	str := map[string]any{"type": "string"}
	schema := map[string]any{"type": "object", "additionalProperties": false, "required": []any{"brief"}, "properties": map[string]any{
		"agent_type": str,
		"brief": map[string]any{"type": "object", "additionalProperties": false, "required": []any{"goal", "scope"}, "properties": map[string]any{
			"goal":  str,
			"files": map[string]any{"type": "array", "items": str},
			"scope": map[string]any{"type": "object"},
		}},
	}}
	data := rejectArgs(t, schema, map[string]any{"agent_type": "implementer", "brief": `{"goal": "g"}, "files": ["a"], "scope": {"mode": "write"}}`})
	trailing, _ := data["json_trailing_members"].([]string)
	if data["json_malformed"] != true || data["json_trailing_text_at"] != 14 || !slices.Equal(trailing, []string{"files", "scope"}) || data["json_trailing_belongs_under"] != "brief" {
		t.Fatalf("malformed = %v at %v trailing = %v under %v", data["json_malformed"], data["json_trailing_text_at"], trailing, data["json_trailing_belongs_under"])
	}
	rep, _ := data["replacement_args"].(map[string]any)
	brief, _ := rep["brief"].(map[string]any)
	if brief["scope"] == nil || brief["files"] == nil {
		t.Fatalf("replacement brief = %#v, want the trailing members inside it", brief)
	}
}

// A string slot that swallowed the rest of the call: the members after the
// value closed are the call's own arguments.
func TestDiagnoseArgumentsSwallowedByJSONText(t *testing.T) {
	str := map[string]any{"type": "string"}
	schema := map[string]any{"type": "object", "additionalProperties": false, "required": []any{"brief"}, "properties": map[string]any{
		"files": map[string]any{"type": "array", "items": str},
		"scope": map[string]any{"type": "object"},
		"brief": map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"goal": str}},
	}}
	data := rejectArgs(t, schema, map[string]any{"brief": `{"goal": "g"}, "files": ["a"], "scope": {"mode": "write"}}`})
	trailing, _ := data["json_trailing_members"].([]string)
	if !slices.Equal(trailing, []string{"files", "scope"}) || data["json_trailing_belongs_under"] != "" {
		t.Fatalf("trailing = %v under %q, want the top level", trailing, data["json_trailing_belongs_under"])
	}
	rep, _ := data["replacement_args"].(map[string]any)
	if rep["files"] == nil || rep["scope"] == nil {
		t.Fatalf("replacement = %#v, want files and scope beside brief", rep)
	}
}

func commandCapabilitySchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []any{"command"},
		"properties": map[string]any{
			"command": map[string]any{"type": "string"},
			"capability_request": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"minProperties":        1,
				"properties": map[string]any{
					"direct_ip": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"properties": map[string]any{
							"declared_destinations": map[string]any{
								"type":  "array",
								"items": map[string]any{"type": "string"},
							},
						},
					},
					"local_listen": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"properties": map[string]any{
							"ports": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}},
						},
					},
					"loopback_connect": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"properties": map[string]any{
							"ports": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}},
						},
					},
					"read_path":    map[string]any{"type": "string"},
					"write_root":   map[string]any{"type": "string"},
					"socket_paths": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				},
			},
		},
	}
}

func TestRelocationDoesNotGuessMissingCapabilityStructure(t *testing.T) {
	schema := commandCapabilitySchema()
	for _, field := range []string{"direct_ip", "local_listen", "loopback_connect"} {
		t.Run(field, func(t *testing.T) {
			data := rejectArgs(t, schema, map[string]any{
				"command": "curl -s http://127.0.0.1:8080/health",
				field:     true,
			})
			assertMisplaced(t, data, []string{field}, "", "capability_request")
			if data["replacement_args"] != nil || data["replacement_args_json"] != nil {
				t.Fatalf("relocation invented capability structure: %#v", data)
			}
		})
	}
}

func TestDiagnosisDoesNotGuessArgumentNamesOrCardinality(t *testing.T) {
	schema := commandCapabilitySchema()
	cases := []struct {
		input string
		value any
	}{
		{input: "read_paths", value: []any{"/tmp"}},
		{input: "write_paths", value: []any{"/tmp"}},
		{input: "write_roots", value: []any{"/tmp"}},
		{input: "socket_path", value: "/tmp/daemon.sock"},
	}
	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			data := rejectArgs(t, schema, map[string]any{
				"command": "ls /tmp",
				tc.input:  tc.value,
			})
			if data["did_you_mean"] != nil || data["replacement_args"] != nil || data["replacement_args_json"] != nil {
				t.Fatalf("unknown intent became an argument repair: %#v", data)
			}
		})
	}
}

func TestRelocationPreservesSchemaAcceptedValues(t *testing.T) {
	for _, value := range []any{true, false, []any{"udp://example.test:123"}, map[string]any{}} {
		encoded, _ := json.Marshal(value)
		t.Run(string(encoded), func(t *testing.T) {
			union := map[string]any{"oneOf": []any{
				map[string]any{"type": "boolean"},
				map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				map[string]any{"type": "object", "additionalProperties": false},
			}}
			schema := map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
				"access": map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"network": union}},
			}}
			args := map[string]any{"network": value}
			data := rejectArgs(t, schema, args)
			replacement, ok := data["replacement_args"].(map[string]any)
			if !ok {
				t.Fatalf("missing validated replacement: %#v", data)
			}
			got, _ := json.Marshal(replacement["access"].(map[string]any)["network"])
			original, _ := json.Marshal(args["network"])
			if string(got) != string(encoded) || string(original) != string(encoded) {
				t.Fatalf("relocation changed the value: got %s, input %s, want %s", got, original, encoded)
			}
		})
	}
}
