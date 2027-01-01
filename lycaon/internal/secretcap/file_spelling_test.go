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
	// Each place keeps its own spelling. For a place the person adds, two
	// spellings of one value leave no single answer.
	if got, err := r.RestoreReviewed(edited, value, after); err != nil || got != strings.Replace(after, "port: 1", "port: 2", 1) {
		t.Errorf("an edit beside the value became %q: %v", got, err)
	}
	if _, err := r.RestoreReviewed(edited+"again: "+secretmatch.ReferenceToken(id), value, after); err == nil {
		t.Error("an unclear spelling was put back")
	}
}

// A hidden part comes back where its mask still stands, and nowhere is a mask
// saved in its stead. The same characters typed by a person stay text.
func TestHiddenPartsComeBackByPlace(t *testing.T) {
	const id, first, second = "9451ac87-2ef0-4647-b55d-92fda6921ec9", "first line of it", "second line of it"
	r := &Resolution{values: map[string]resolvedValue{id: {id: id, value: first + "\n" + second}}}
	ref := secretmatch.ReferenceToken(id)
	part := "***bold***\na: " + first + "\nb: " + second + "\nport: 1\n"
	for name, tc := range map[string]struct {
		shown          []string
		approved, want string
	}{
		"no part is hidden":     {[]string{"key: " + first + "\n" + second + "\n"}, "***bold***\n***\nkey: " + ref + "\n", "***bold***\n***\nkey: " + first + "\n" + second + "\n"},
		"text beside":           {[]string{part}, "***bold***\na: ***\nb: ***\nport: 2\n", strings.Replace(part, "1", "2", 1)},
		"less ordinary stars":   {[]string{part}, "bold\na: ***\nb: ***\nport: 1\n", strings.Replace(part, "***bold***", "bold", 1)},
		"more ordinary stars":   {[]string{part}, "***bold***\na: ***\nb: ***\nport: 1\n***end***\n", part + "***end***\n"},
		"one part removed":      {[]string{part}, "***bold***\nb: ***\nport: 1\n", strings.Replace(part, "a: "+first+"\n", "", 1)},
		"all parts removed":     {[]string{part}, "***bold***\nport: 1\n", "***bold***\nport: 1\n"},
		"earlier part kept":     {[]string{part, "port: 2\n"}, "a: ***\nport: 2\n", "a: " + first + "\nport: 2\n"},
		"same review as before": {[]string{"a: " + first + "\n", "a: " + second + "\n"}, "a: ***\n", "a: " + second + "\n"},
		"stars for a part":      {[]string{part}, "***bold***\nb: ***\nport: ***\n", ""},
		"one of two alike":      {[]string{"+" + first + "\n+" + second + "\nend"}, "+***\nend!", ""},
		"both of two alike":     {[]string{"+" + first + "\n+" + second + "\nend"}, "+***\n+***\nend!", "+" + first + "\n+" + second + "\nend!"},
		"note beside a part":    {[]string{part}, "***bold***\na: *** # old\nb: ***\nport: 1\n", strings.Replace(part, first, first+" # old", 1)},
		"stars for a bare part": {[]string{"key\n" + first + "\nport: 1\n"}, "key\nport: 1\n***note***\n", ""},
	} {
		got, err := r.RestoreReviewed(tc.approved, tc.shown...)
		if (err != nil) != (tc.want == "") || got != tc.want {
			t.Errorf("%s: got %q and %v, want %q", name, got, err, tc.want)
		}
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
