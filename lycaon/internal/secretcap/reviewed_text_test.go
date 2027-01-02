package secretcap

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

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
