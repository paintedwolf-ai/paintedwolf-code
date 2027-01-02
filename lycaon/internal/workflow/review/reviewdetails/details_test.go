package reviewdetails

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/workflow/review/internal/reviewmint"
)

func TestMintRejectsZeroPermit(t *testing.T) {
	payload := map[string]any{"paintedwolf.review_reason": "x"}
	got, err := Mint(reviewmint.Permit{}, payload)
	if err == nil {
		t.Fatal("Mint(zero permit) succeeded, want error")
	}
	if got != nil || got.Authenticated() || got.SourceSymbol() != "" {
		t.Fatalf("Mint(zero permit) returned carrier %#v (authenticated=%v, source=%q), want nil unauthenticated carrier", got, got.Authenticated(), got.SourceSymbol())
	}

	// Positive control: the same payload succeeds when paired with an issued permit.
	valid, err := Mint(reviewmint.IssuePermit(), payload)
	if err != nil {
		t.Fatalf("Mint(issued permit) failed for same payload: %v", err)
	}
	if valid == nil || !valid.Authenticated() || valid.SourceSymbol() != ProducerSymbol {
		t.Fatalf("Mint(issued permit) = (%#v, auth=%v, source=%q), want authenticated producer carrier", valid, valid.Authenticated(), valid.SourceSymbol())
	}
}

func TestMintDeepCopiesSlicesAndFixesProducer(t *testing.T) {
	missing := []string{"reviewer-a", "reviewer-b"}
	input := map[string]any{
		"paintedwolf.review_missing_reviewers": missing,
		"paintedwolf.review_reason":            "missing_reviewers",
		"paintedwolf.review_attempt":           2,
		"paintedwolf.review_empty_set_asides":  []string{},
		"paintedwolf.review_uncited_reviewers": []string(nil),
	}
	d, err := Mint(reviewmint.IssuePermit(), input)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if !d.Authenticated() {
		t.Fatal("Mint must return an authenticated carrier")
	}
	if got := d.SourceSymbol(); got != ProducerSymbol {
		t.Fatalf("SourceSymbol = %q, want %q", got, ProducerSymbol)
	}

	missing[0] = "tampered"
	input["paintedwolf.review_reason"] = "tampered"

	if got, ok := d.Value("paintedwolf.review_reason"); !ok || got != "missing_reviewers" {
		t.Fatalf("Value(review_reason) = (%v, %v), want missing_reviewers", got, ok)
	}
	gotMissing, ok := d.Value("paintedwolf.review_missing_reviewers")
	if !ok {
		t.Fatal("Value(review_missing_reviewers) missing")
	}
	gotMissingSlice := gotMissing.([]string)
	if !slices.Equal(gotMissingSlice, []string{"reviewer-a", "reviewer-b"}) {
		t.Fatalf("Value(review_missing_reviewers) = %v, want original slice", gotMissingSlice)
	}
	gotMissingSlice[1] = "mutated-after-read"
	again, _ := d.Value("paintedwolf.review_missing_reviewers")
	if !slices.Equal(again.([]string), []string{"reviewer-a", "reviewer-b"}) {
		t.Fatalf("subsequent Value(review_missing_reviewers) = %v, want isolated copy", again)
	}

	cloned := d.CloneValues()
	emptySlice, ok := cloned["paintedwolf.review_empty_set_asides"].([]string)
	if !ok || emptySlice == nil || len(emptySlice) != 0 {
		t.Fatalf("empty_set_asides = %#v, want non-nil empty []string", cloned["paintedwolf.review_empty_set_asides"])
	}
	nilSlice, ok := cloned["paintedwolf.review_uncited_reviewers"].([]string)
	if !ok || nilSlice != nil {
		t.Fatalf("uncited_reviewers = %#v, want nil []string", cloned["paintedwolf.review_uncited_reviewers"])
	}
}

func TestMintRejectsWrongDomainAndMismatchedTypes(t *testing.T) {
	cases := []struct {
		name   string
		values map[string]any
	}{
		{
			name:   "wrong_domain_session_role",
			values: map[string]any{"paintedwolf.session_role": "worker"},
		},
		{
			name:   "wrong_domain_operation",
			values: map[string]any{"paintedwolf.operation": "write"},
		},
		{
			name:   "undeclared_fact",
			values: map[string]any{"paintedwolf.review_bogus": "x"},
		},
		{
			name:   "wrong_type_int_for_string",
			values: map[string]any{"paintedwolf.review_reason": 42},
		},
		{
			name:   "wrong_type_string_for_int",
			values: map[string]any{"paintedwolf.review_attempt": "two"},
		},
		{
			name:   "wrong_type_string_for_list",
			values: map[string]any{"paintedwolf.review_missing_reviewers": "reviewer-a"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Mint(reviewmint.IssuePermit(), tc.values)
			if err == nil {
				t.Fatalf("Mint(%v) succeeded, want rejection", tc.values)
			}
			if got != nil || got.Authenticated() || got.SourceSymbol() != "" {
				t.Fatalf("Mint(%v) returned carrier %#v (authenticated=%v, source=%q), want nil unauthenticated carrier", tc.values, got, got.Authenticated(), got.SourceSymbol())
			}
		})
	}
}

func TestDetailsNilAndZeroReceivers(t *testing.T) {
	var nilD *Details
	if nilD.Authenticated() {
		t.Fatal("nil Details must not be authenticated")
	}
	if nilD.SourceSymbol() != "" {
		t.Fatalf("nil Details.SourceSymbol = %q, want empty", nilD.SourceSymbol())
	}
	if _, ok := nilD.Value("paintedwolf.review_reason"); ok {
		t.Fatal("nil Details.Value must return false")
	}
	if got := nilD.CloneValues(); got != nil {
		t.Fatalf("nil Details.CloneValues = %#v, want nil", got)
	}

	zeroD := &Details{}
	if zeroD.Authenticated() {
		t.Fatal("zero-literal Details must not be authenticated")
	}
	if zeroD.SourceSymbol() != "" {
		t.Fatalf("zero-literal Details.SourceSymbol = %q, want empty", zeroD.SourceSymbol())
	}

	emptyD, err := Mint(reviewmint.IssuePermit(), nil)
	if err != nil {
		t.Fatalf("Mint(nil): %v", err)
	}
	if !emptyD.Authenticated() || emptyD.SourceSymbol() != ProducerSymbol {
		t.Fatalf("Mint(nil) auth=%v sym=%q", emptyD.Authenticated(), emptyD.SourceSymbol())
	}
	if got := emptyD.CloneValues(); got != nil {
		t.Fatalf("Mint(nil).CloneValues = %#v, want nil", got)
	}
}

func TestDetailsJSONRoundTripAndFailClosed(t *testing.T) {
	input := map[string]any{
		"paintedwolf.review_reason":           "claim c1 status hardening is not declared",
		"paintedwolf.review_expected_call":    "{claims: [{id, statement, status?: claimed}], verdict: CLAIMED}",
		"paintedwolf.review_attempt":          2,
		"paintedwolf.review_iteration_cap":    3,
		"paintedwolf.review_unknown_groups":   []string{"group:x"},
		"paintedwolf.review_empty_set_asides": []string{},
	}
	orig, err := Mint(reviewmint.IssuePermit(), input)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var restored Details
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if !restored.Authenticated() || restored.SourceSymbol() != ProducerSymbol {
		t.Fatalf("restored auth=%v sym=%q", restored.Authenticated(), restored.SourceSymbol())
	}
	if !reflect.DeepEqual(restored.CloneValues(), orig.CloneValues()) {
		t.Fatalf("restored = %#v, want %#v", restored.CloneValues(), orig.CloneValues())
	}

	if _, err := json.Marshal(&Details{}); err == nil {
		t.Fatal("unauthenticated Details marshaled without error")
	}
	for _, bad := range []string{
		`{"paintedwolf.not_declared":"x"}`,
		`{"paintedwolf.review_attempt":"two"}`,
		`{"paintedwolf.review_unknown_groups":[1]}`,
	} {
		var d Details
		if err := json.Unmarshal([]byte(bad), &d); err == nil {
			t.Errorf("Unmarshal(%s) succeeded, want error", bad)
		}
	}
}
