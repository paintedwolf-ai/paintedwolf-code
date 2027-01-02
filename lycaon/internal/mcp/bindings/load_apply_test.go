package bindings_test

import (
	"math"
	"testing"

	"github.com/lycaon/lycaon/internal/mcp/bindings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
)

func TestLoadEqualsOnNonBoolFails(t *testing.T) {
	raw := []byte(`id: bad
provider_id: s
tool_name: t
schema: {type: object}
fields:
  - key: x
    type: string
    path: /x
    equals: started
`)
	_, err := bindings.LoadBytes("bad", raw)
	if err == nil {
		t.Fatal("expected equals/type error")
	}
}

func TestApplySuccess(t *testing.T) {
	list := extpackstest.MCPBindings(t)
	result := `{"id":"ISSUE-1","count":3,"state":{"type":"started","name":"In Progress"}}`
	matched, fields, err := bindings.Apply(list, "fixture", "echo", result)
	testutil.FailErr(t, "Apply", err)
	if !matched {
		t.Fatal("expected match")
	}
	if fields["issue_id"] != "ISSUE-1" {
		t.Fatalf("issue_id=%v", fields["issue_id"])
	}
	if fields["state_type"] != "started" {
		t.Fatalf("state_type=%v", fields["state_type"])
	}
	if fields["is_started"] != true {
		t.Fatalf("is_started=%v", fields["is_started"])
	}
	if fields["item_count"] != int64(3) {
		t.Fatalf("item_count=%v (%T)", fields["item_count"], fields["item_count"])
	}
}

func TestApplyEqualsFalse(t *testing.T) {
	list := extpackstest.MCPBindings(t)
	result := `{"id":"ISSUE-1","count":1,"state":{"type":"completed","name":"Done"}}`
	matched, fields, err := bindings.Apply(list, "fixture", "echo", result)
	testutil.FailErr(t, "Apply", err)
	if !matched {
		t.Fatal("expected match")
	}
	if fields["is_started"] != false {
		t.Fatalf("is_started=%v", fields["is_started"])
	}
}

func TestApplyInvalidJSON(t *testing.T) {
	list := extpackstest.MCPBindings(t)
	matched, fields, err := bindings.Apply(list, "fixture", "echo", "not-json")
	testutil.FailErr(t, "Apply", err)
	if matched || fields != nil {
		t.Fatalf("matched=%v fields=%v", matched, fields)
	}
}

func TestApplySchemaFail(t *testing.T) {
	list := extpackstest.MCPBindings(t)
	// missing required id/state
	matched, fields, err := bindings.Apply(list, "fixture", "echo", `{"count":1}`)
	testutil.FailErr(t, "Apply", err)
	if matched || fields != nil {
		t.Fatalf("matched=%v fields=%v", matched, fields)
	}
}

func TestLoadInvalidSchema(t *testing.T) {
	// Valid YAML map whose schema value fails JSON Schema compilation (properties must be an object).
	broken := []byte(`id: bad_schema
provider_id: s
tool_name: t
schema:
  type: object
  properties: "not-an-object"
fields: []
`)
	_, err := bindings.LoadBytes("bad_schema", broken)
	if err == nil {
		t.Fatal("expected schema compile error")
	}
}

func TestApplyLosslessNumbersFractionAndTrailingText(t *testing.T) {
	raw := []byte(`id: num_check
provider_id: p
tool_name: t
schema:
  type: object
  required: [n]
  properties:
    n: {type: number}
    label: {}
    tag: {}
fields:
  - key: count
    type: int
    path: /n
  - key: label_text
    type: string
    path: /label
  - key: is_forty_two
    type: bool
    path: /tag
    equals: "42"
`)
	b, err := bindings.LoadBytes("num_check", raw)
	testutil.FailErr(t, "LoadBytes", err)
	list := []bindings.Binding{b}

	for _, tc := range []struct {
		name string
		body string
		want int64
	}{
		{name: "whole number above 2^53", body: `{"n":9007199254740993}`, want: int64(9007199254740993)},
		{name: "whole decimal 3.0", body: `{"n":3.0}`, want: int64(3)},
		{name: "scientific whole 1e3", body: `{"n":1e3}`, want: int64(1000)},
		{name: "negative whole", body: `{"n":-12}`, want: int64(-12)},
		{name: "lowest whole number", body: `{"n":-9223372036854775808}`, want: math.MinInt64},
		{name: "zeros a negative exponent removes", body: `{"n":1200e-2}`, want: int64(12)},
		{name: "zero with a huge exponent", body: `{"n":0.0e99999999999999999999}`, want: int64(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			matched, fields, err := bindings.Apply(list, "p", "t", tc.body)
			testutil.FailErr(t, "Apply", err)
			if !matched {
				t.Fatal("expected match")
			}
			if got, ok := fields["count"].(int64); !ok || got != tc.want {
				t.Fatalf("count = %v (%T), want int64(%d)", fields["count"], fields["count"], tc.want)
			}
		})
	}

	t.Run("fraction is not coerced to int", func(t *testing.T) {
		matched, fields, err := bindings.Apply(list, "p", "t", `{"n":3.5}`)
		testutil.FailErr(t, "Apply", err)
		if !matched {
			t.Fatal("expected schema match for number")
		}
		if _, exists := fields["count"]; exists {
			t.Fatalf("fraction must not coerce to int, got %v", fields["count"])
		}
	})

	t.Run("whole number outside int64 range is rejected", func(t *testing.T) {
		for _, body := range []string{`{"n":9223372036854775808}`, `{"n":1e30}`, `{"n":12e-1}`} {
			matched, fields, err := bindings.Apply(list, "p", "t", body)
			testutil.FailErr(t, "Apply", err)
			if !matched {
				t.Fatalf("%s: expected schema match for number", body)
			}
			if _, exists := fields["count"]; exists {
				t.Fatalf("%s must not coerce to int, got %v", body, fields["count"])
			}
		}
	})

	t.Run("number is refused for text and equals fields", func(t *testing.T) {
		matched, fields, err := bindings.Apply(list, "p", "t", `{"n":1,"label":42,"tag":42}`)
		testutil.FailErr(t, "Apply", err)
		if !matched {
			t.Fatal("expected schema match")
		}
		if _, exists := fields["label_text"]; exists {
			t.Fatalf("number must not coerce to string, got %v", fields["label_text"])
		}
		if fields["is_forty_two"] != false {
			t.Fatalf("numeric value must not match string equals, got %v", fields["is_forty_two"])
		}
	})

	t.Run("trailing text after object is rejected", func(t *testing.T) {
		matched, fields, err := bindings.Apply(list, "p", "t", `{"n":9007199254740993} trailing`)
		testutil.FailErr(t, "Apply", err)
		if matched || fields != nil {
			t.Fatalf("trailing text must not match: matched=%v fields=%v", matched, fields)
		}
	})
}

func TestApplySlashPointerSelectsEmptyKey(t *testing.T) {
	raw := []byte(`id: empty_key
provider_id: p
tool_name: t
schema:
  type: object
fields:
  - key: empty_val
    type: string
    path: /
`)
	b, err := bindings.LoadBytes("empty_key", raw)
	testutil.FailErr(t, "LoadBytes", err)
	list := []bindings.Binding{b}

	matched, fields, err := bindings.Apply(list, "p", "t", `{"":"root-empty","other":"ignored"}`)
	testutil.FailErr(t, "Apply with empty key", err)
	if !matched {
		t.Fatal("expected match")
	}
	if fields["empty_val"] != "root-empty" {
		t.Fatalf("empty_val = %v, want root-empty", fields["empty_val"])
	}

	matched, fields, err = bindings.Apply(list, "p", "t", `{"other":"no-empty-key"}`)
	testutil.FailErr(t, "Apply without empty key", err)
	if !matched {
		t.Fatal("expected schema match")
	}
	if _, exists := fields["empty_val"]; exists {
		t.Fatalf("pointer / must not return whole document when empty key is absent, got %v", fields["empty_val"])
	}
}

func TestApplyExactLargeIntegerSchemaConstraint(t *testing.T) {
	raw := []byte(`id: exact_big_int
provider_id: p
tool_name: t
schema:
  type: object
  required: [n]
  properties:
    n:
      const: 9007199254740993
fields:
  - key: n
    type: int
    path: /n
`)
	b, err := bindings.LoadBytes("exact_big_int", raw)
	testutil.FailErr(t, "LoadBytes", err)
	list := []bindings.Binding{b}

	matched, fields, err := bindings.Apply(list, "p", "t", `{"n":9007199254740993}`)
	testutil.FailErr(t, "Apply exact 2^53+1", err)
	if !matched {
		t.Fatal("expected exact match for 9007199254740993")
	}
	if fields["n"] != int64(9007199254740993) {
		t.Fatalf("n = %v, want int64(9007199254740993)", fields["n"])
	}

	matched, fields, err = bindings.Apply(list, "p", "t", `{"n":9007199254740992}`)
	testutil.FailErr(t, "Apply rounded neighbor 2^53", err)
	if matched || fields != nil {
		t.Fatalf("rounded neighbor 9007199254740992 must not match const 9007199254740993: matched=%v fields=%v", matched, fields)
	}
}
