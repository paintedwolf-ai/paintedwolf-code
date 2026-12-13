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
	rd := NewReviewDetails("review.producer", inputMap)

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
