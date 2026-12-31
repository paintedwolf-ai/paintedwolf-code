package workerrecords_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/workerrecords"
)

func TestTextList(t *testing.T) {
	input := []string{" first ", "second"}
	for _, tc := range []struct {
		raw  any
		want []string
	}{
		{nil, nil}, {[]string(nil), nil}, {[]any(nil), nil},
		{[]string{}, []string{}}, {[]any{}, []string{}},
		{input, []string{"first", "second"}},
		{[]any{" first ", "second"}, []string{"first", "second"}},
	} {
		got, err := workerrecords.TextList(tc.raw)
		if err != nil || (got == nil) != (tc.want == nil) || !slices.Equal(got, tc.want) {
			t.Errorf("TextList(%#v) = %#v, %v, want %#v", tc.raw, got, err, tc.want)
		}
	}
	if input[0] != " first " {
		t.Errorf("source changed to %q", input)
	}
	for _, tc := range []struct {
		raw   any
		index int
	}{
		{"file", -1}, {map[string]any{}, -1}, {[]any{nil}, 0},
		{[]any{"file", 7, nil}, 1}, {[]any{" "}, 0},
		{[]string{"file", ""}, 1}, {[]string{"\t"}, 0},
	} {
		got, err := workerrecords.TextList(tc.raw)
		var bad *workerrecords.TextListError
		if got != nil || !errors.As(err, &bad) || bad.Index != tc.index {
			t.Errorf("TextList(%#v) = %#v, %v, want invalid index %d", tc.raw, got, err, tc.index)
		}
	}
}
