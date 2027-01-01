package secretcap

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
)

// What a person approves is saved in the spelling the review hid, with the
// changes that the person made.
func TestAReviewedTextGetsItsSpellingBack(t *testing.T) {
	const id, value = "9451ac87-2ef0-4647-b55d-92fda6921ec9", "line one\nline \"two\""
	const other, otherValue = "9451ac87-2ef0-4647-b55d-92fda6921eca", "other-synthetic-value"
	r := &Resolution{values: map[string]resolvedValue{id: {id: id, value: value}, other: {id: other, value: otherValue}}}
	quoted, err := r.QuoteForFile("Bearer " + value)
	testutil.FailErr(t, "quote", err)
	before, after := "key: "+otherValue+"\nport: 1\n", "key: "+quoted+"\nport: 1\n"
	shown := r.ReferenceEchoes(after)
	if strings.Contains(shown, "line") {
		t.Fatalf("the review shows %q", shown)
	}
	edited := strings.Replace(shown, "port: 1", "port: 2", 1)
	for approved, want := range map[string]string{
		shown:                     after,
		edited:                    strings.Replace(after, "port: 1", "port: 2", 1),
		r.ReferenceEchoes(before): before,
		"typed: " + secretmatch.ReferenceToken(id): "typed: " + strings.TrimSuffix(strings.TrimPrefix(quoted, `"Bearer `), `"`),
	} {
		got, err := r.RestoreReviewed(approved, before, after)
		testutil.FailErr(t, "restore", err)
		if got != want {
			t.Errorf("%q became %q, want %q", approved, got, want)
		}
	}
	// Two spellings of one value leave no single answer once the text changed.
	if _, err := r.RestoreReviewed(edited, value, after); err == nil {
		t.Error("an unclear spelling was put back")
	}
}

// The mask is ordinary text in a review that hides no part of a value, as in
// Markdown. Where a part is hidden, an edit that keeps it is refused.
func TestAnEditedReviewMayHoldTheMaskAsText(t *testing.T) {
	const id, value = "9451ac87-2ef0-4647-b55d-92fda6921ec9", "first line of it\nsecond line of it"
	r := &Resolution{values: map[string]resolvedValue{id: {id: id, value: value}}}
	ref := secretmatch.ReferenceToken(id)
	got, err := r.RestoreReviewed("***bold***\n***\nkey: "+ref+"\n", "key: "+value+"\n")
	testutil.FailErr(t, "restore", err)
	if want := "***bold***\n***\nkey: " + value + "\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	const part = "***\n+second line of it\n"
	masked := r.ReferenceEchoes(part)
	if _, err := r.RestoreReviewed(strings.Replace(masked, "***\n", "", 1)+"more", part); err == nil {
		t.Error("a hidden part was saved as its mask")
	}
	if got, err := r.RestoreReviewed("nothing hidden", part); err != nil || got != "nothing hidden" {
		t.Errorf("got %q and %v", got, err)
	}
}

// A spelling found by its place hides like the known ones.
func TestANotedSpellingIsHidden(t *testing.T) {
	const id, value = "9451ac87-2ef0-4647-b55d-92fda6921ec9", "line one\nline two"
	r := &Resolution{values: map[string]resolvedValue{id: {id: id, value: value}}}
	const spelled = "|-\n    line one\n    line two"
	r.NoteSpelling(id, spelled)
	if got, want := r.ReferenceEchoes("key: "+spelled+"\n"), "key: "+secretmatch.ReferenceToken(id)+"\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A secret that is part of another one is not found again inside it.
func TestAReviewedTextTellsNestedSecretsApart(t *testing.T) {
	const outer, inner = "9451ac87-2ef0-4647-b55d-92fda6921ec9", "9451ac87-2ef0-4647-b55d-92fda6921eca"
	const part = "inner \"synthetic\""
	r := &Resolution{values: map[string]resolvedValue{
		outer: {id: outer, value: "outer " + part + " end"}, inner: {id: inner, value: part},
	}}
	// The file states the outer value escaped and the inner one plain.
	text := `whole: "outer inner \"synthetic\" end"` + "\npart: '" + part + "'\nport: 1\n"
	edited := strings.Replace(r.ReferenceEchoes(text), "port: 1", "port: 2", 1)
	got, err := r.RestoreReviewed(edited, text)
	testutil.FailErr(t, "restore", err)
	if want := strings.Replace(text, "port: 1", "port: 2", 1); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
