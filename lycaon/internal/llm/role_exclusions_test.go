package llm

import "testing"

func TestMatchModelIDPatternAnchorsEntireRegexAlternation(t *testing.T) {
	cases := []struct {
		pattern string
		id      string
		want    bool
	}{
		{pattern: "re:foo|bar", id: "foo", want: true},
		{pattern: "re:foo|bar", id: "bar", want: true},
		{pattern: "re:foo|bar", id: "foo-extra", want: false},
		{pattern: "re:foo|bar", id: "pre-foo", want: false},
		{pattern: "re:foo|bar", id: "pre-bar", want: false},
		{pattern: "re:foo|bar", id: "bar-extra", want: false},
		{pattern: "re:^foo|bar$", id: "foo", want: true},
		{pattern: "re:^foo|bar$", id: "bar", want: true},
		{pattern: "re:^foo|bar$", id: "foo-extra", want: false},
		{pattern: "re:^foo|bar$", id: "pre-bar", want: false},
		{pattern: `re:foo\$`, id: "foo$", want: true},
		{pattern: `re:foo\$`, id: "foo", want: false},
		{pattern: "foo*", id: "foo-extra", want: true},
		{pattern: "foo", id: "foo-extra", want: false},
	}
	for _, tc := range cases {
		got, err := MatchModelIDPattern(tc.pattern, tc.id)
		if err != nil {
			t.Fatalf("MatchModelIDPattern(%q, %q) err = %v", tc.pattern, tc.id, err)
		}
		if got != tc.want {
			t.Errorf("MatchModelIDPattern(%q, %q) = %v, want %v", tc.pattern, tc.id, got, tc.want)
		}
	}
}
