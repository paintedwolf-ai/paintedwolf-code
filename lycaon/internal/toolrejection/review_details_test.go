package toolrejection

import (
	"slices"
	"testing"
)

func TestReviewDetailsDeepCopiesMutableSlicesOnCaptureAndReturn(t *testing.T) {
	t.Parallel()

	inputHandles := []string{"handle#1", "handle#2"}
	inputMap := map[string]any{
		"paintedwolf.review_observed_handles": inputHandles,
		"paintedwolf.review_reason":           "initial_reason",
	}
	rd := NewReviewDetails("  review.producer  ", inputMap)

	if !rd.Authenticated() {
		t.Fatal("NewReviewDetails must be authenticated")
	}
	if got := rd.SourceSymbol(); got != "review.producer" {
		t.Fatalf("SourceSymbol() = %q, want %q", got, "review.producer")
	}

	// Mutating the caller's input slice and map after capture must not affect rd.
	inputHandles[0] = "mutated-input"
	inputMap["paintedwolf.review_reason"] = "mutated-reason"
	inputMap["paintedwolf.extra"] = "injected"

	gotRaw, ok := rd.Value("paintedwolf.review_observed_handles")
	if !ok {
		t.Fatal("missing paintedwolf.review_observed_handles")
	}
	gotSlice, ok := gotRaw.([]string)
	if !ok || !slices.Equal(gotSlice, []string{"handle#1", "handle#2"}) {
		t.Fatalf("after input mutation: Value() = %v, want [handle#1 handle#2]", gotRaw)
	}

	// Mutating the slice returned by Value() must not affect subsequent reads.
	gotSlice[1] = "mutated-returned-value"
	gotAgain, _ := rd.Value("paintedwolf.review_observed_handles")
	if s, _ := gotAgain.([]string); !slices.Equal(s, []string{"handle#1", "handle#2"}) {
		t.Fatalf("after Value() mutation: Value() = %v, want [handle#1 handle#2]", gotAgain)
	}

	// Mutating the map and slice returned by CloneValues() must not affect rd.
	cloned := rd.CloneValues()
	clonedSlice := cloned["paintedwolf.review_observed_handles"].([]string)
	clonedSlice[0] = "mutated-cloned"
	cloned["paintedwolf.review_reason"] = "mutated-cloned-reason"

	afterClone := rd.CloneValues()
	if s, _ := afterClone["paintedwolf.review_observed_handles"].([]string); !slices.Equal(s, []string{"handle#1", "handle#2"}) {
		t.Fatalf("after CloneValues() mutation: handles = %v, want [handle#1 handle#2]", s)
	}
	if afterClone["paintedwolf.review_reason"] != "initial_reason" {
		t.Fatalf("after CloneValues() mutation: reason = %v, want initial_reason", afterClone["paintedwolf.review_reason"])
	}
}

func TestReviewDetailsNestedIsolationAndNilVsEmptyFidelity(t *testing.T) {
	t.Parallel()

	nestedMap := map[string]any{"inner": []string{"a"}, "empty": []string{}}
	nestedListMap := []map[string]any{{"k": []string{"v1"}}}
	nestedAny := []any{[]string{"x"}, map[string]any{"m": "orig"}}

	rd := NewReviewDetails("review.producer", map[string]any{
		"nil_strings":    []string(nil),
		"empty_strings":  []string{},
		"nil_map":        map[string]any(nil),
		"empty_map":      map[string]any{},
		"nested_map":     nestedMap,
		"nil_list_map":   []map[string]any(nil),
		"empty_list_map": []map[string]any{},
		"list_map":       nestedListMap,
		"nil_any":        []any(nil),
		"empty_any":      []any{},
		"nested_any":     nestedAny,
		"nil_value":      nil,
	})

	// Mutate caller's nested inputs after capture.
	nestedMap["inner"].([]string)[0] = "mutated"
	nestedMap["added"] = true
	nestedListMap[0]["k"].([]string)[0] = "mutated"
	nestedAny[0].([]string)[0] = "mutated"
	nestedAny[1].(map[string]any)["m"] = "mutated"

	assertReviewDetailsNilVsEmpty(t, rd)

	// Verify Value() returns isolated deep copies for nested containers.
	gotMapRaw, ok := rd.Value("nested_map")
	if !ok {
		t.Fatal("missing nested_map")
	}
	gotMap := gotMapRaw.(map[string]any)
	if !slices.Equal(gotMap["inner"].([]string), []string{"a"}) {
		t.Fatalf("nested_map.inner = %v, want [a]", gotMap["inner"])
	}
	if _, leaked := gotMap["added"]; leaked {
		t.Fatal("nested_map leaked caller addition")
	}
	if emptyVal, ok := gotMap["empty"].([]string); !ok || emptyVal == nil || len(emptyVal) != 0 {
		t.Fatalf("nested_map.empty = %#v, want non-nil empty []string", gotMap["empty"])
	}
	gotMap["inner"].([]string)[0] = "mutated-return"

	gotListMapRaw, _ := rd.Value("list_map")
	gotListMap := gotListMapRaw.([]map[string]any)
	if !slices.Equal(gotListMap[0]["k"].([]string), []string{"v1"}) {
		t.Fatalf("list_map[0].k = %v, want [v1]", gotListMap[0]["k"])
	}
	gotListMap[0]["k"].([]string)[0] = "mutated-return"

	gotAnyRaw, _ := rd.Value("nested_any")
	gotAny := gotAnyRaw.([]any)
	if !slices.Equal(gotAny[0].([]string), []string{"x"}) || gotAny[1].(map[string]any)["m"] != "orig" {
		t.Fatalf("nested_any = %#v, want [[x] map[m:orig]]", gotAny)
	}
	gotAny[0].([]string)[0] = "mutated-return"
	gotAny[1].(map[string]any)["m"] = "mutated-return"

	// Re-read via CloneValues to prove Value() return mutations did not escape.
	cloned := rd.CloneValues()
	if !slices.Equal(cloned["nested_map"].(map[string]any)["inner"].([]string), []string{"a"}) {
		t.Fatalf("after return mutation: nested_map.inner = %v", cloned["nested_map"])
	}
	if !slices.Equal(cloned["list_map"].([]map[string]any)[0]["k"].([]string), []string{"v1"}) {
		t.Fatalf("after return mutation: list_map = %v", cloned["list_map"])
	}
	clonedAny := cloned["nested_any"].([]any)
	if !slices.Equal(clonedAny[0].([]string), []string{"x"}) || clonedAny[1].(map[string]any)["m"] != "orig" {
		t.Fatalf("after return mutation: nested_any = %#v", clonedAny)
	}
}

func assertReviewDetailsNilVsEmpty(t *testing.T, rd *ReviewDetails) {
	t.Helper()
	if v, ok := rd.Value("nil_strings"); !ok || v.([]string) != nil {
		t.Fatalf("nil_strings = (%#v, %v), want (nil []string, true)", v, ok)
	}
	if v, ok := rd.Value("empty_strings"); !ok || v.([]string) == nil || len(v.([]string)) != 0 {
		t.Fatalf("empty_strings = (%#v, %v), want (non-nil empty []string, true)", v, ok)
	}
	if v, ok := rd.Value("nil_map"); !ok || v.(map[string]any) != nil {
		t.Fatalf("nil_map = (%#v, %v), want (nil map, true)", v, ok)
	}
	if v, ok := rd.Value("empty_map"); !ok || v.(map[string]any) == nil || len(v.(map[string]any)) != 0 {
		t.Fatalf("empty_map = (%#v, %v), want (non-nil empty map, true)", v, ok)
	}
	if v, ok := rd.Value("nil_list_map"); !ok || v.([]map[string]any) != nil {
		t.Fatalf("nil_list_map = (%#v, %v), want (nil []map[string]any, true)", v, ok)
	}
	if v, ok := rd.Value("empty_list_map"); !ok || v.([]map[string]any) == nil || len(v.([]map[string]any)) != 0 {
		t.Fatalf("empty_list_map = (%#v, %v), want (non-nil empty []map[string]any, true)", v, ok)
	}
	if v, ok := rd.Value("nil_any"); !ok || v.([]any) != nil {
		t.Fatalf("nil_any = (%#v, %v), want (nil []any, true)", v, ok)
	}
	if v, ok := rd.Value("empty_any"); !ok || v.([]any) == nil || len(v.([]any)) != 0 {
		t.Fatalf("empty_any = (%#v, %v), want (non-nil empty []any, true)", v, ok)
	}
	if v, ok := rd.Value("nil_value"); !ok || v != nil {
		t.Fatalf("nil_value = (%#v, %v), want (nil, true)", v, ok)
	}
	if _, ok := rd.Value("missing_key"); ok {
		t.Fatal("missing_key must report ok=false")
	}
}

func TestReviewDetailsNilAndZeroReceivers(t *testing.T) {
	t.Parallel()

	var nilRD *ReviewDetails
	if nilRD.Authenticated() {
		t.Fatal("nil ReviewDetails must not be authenticated")
	}
	if got := nilRD.SourceSymbol(); got != "" {
		t.Fatalf("nil SourceSymbol() = %q, want empty", got)
	}
	if v, ok := nilRD.Value("any"); ok || v != nil {
		t.Fatalf("nil Value() = (%#v, %v), want (nil, false)", v, ok)
	}
	if got := nilRD.CloneValues(); got != nil {
		t.Fatalf("nil CloneValues() = %#v, want nil", got)
	}

	zeroRD := &ReviewDetails{}
	if zeroRD.Authenticated() {
		t.Fatal("zero-literal ReviewDetails must not be authenticated")
	}

	emptyInput := NewReviewDetails("review.producer", nil)
	if !emptyInput.Authenticated() {
		t.Fatal("NewReviewDetails(..., nil) must be authenticated")
	}
	if _, ok := emptyInput.Value("missing"); ok {
		t.Fatal("NewReviewDetails(..., nil).Value() must return false")
	}
	if got := emptyInput.CloneValues(); got != nil {
		t.Fatalf("NewReviewDetails(..., nil).CloneValues() = %#v, want nil", got)
	}
}
