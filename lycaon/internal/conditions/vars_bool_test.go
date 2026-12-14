package conditions_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
)

func TestBoolVarAndDotPathTruthyRequireTypedBool(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		val  any
		want bool
	}{
		{"bool_true", true, true},
		{"bool_false", false, false},
		{"string_true", "true", false},
		{"string_false_cap", "False", false},
		{"string_yes", "yes", false},
		{"string_no", "no", false},
		{"string_zero", "0", false},
		{"int_one", 1, false},
		{"map", map[string]any{"a": true}, false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := conditions.BoolVar(map[string]any{"flag": tc.val}, "flag"); got != tc.want {
				t.Fatalf("BoolVar(%#v) = %v, want %v", tc.val, got, tc.want)
			}
			nested := map[string]any{"human_approval": map[string]any{"approved": tc.val}}
			if got := conditions.DotPathTruthy(nested, "human_approval.approved"); got != tc.want {
				t.Fatalf("DotPathTruthy(%#v) = %v, want %v", tc.val, got, tc.want)
			}
		})
	}
}
