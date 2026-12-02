package secretmatch

import "testing"

func TestDecodeURLTextBoundaries(t *testing.T) {
	for _, tc := range []struct{ name, raw, path, query string }{
		{"trailing-percent", "tail%", "tail%", "tail%"},
		{"one-hex", "%41%a", "A%a", "A%a"},
		{"single-pass", "%2541", "%41", "%41"},
		{"plus", "a+b%2Bc", "a+b+c", "a b+c"},
		{"malformed-before", "%zz%4a", "%zzJ", "%zzJ"},
		{"malformed-after", "%4a%zz", "J%zz", "J%zz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if DecodeURLText(tc.raw, false) != tc.path || DecodeURLText(tc.raw, true) != tc.query {
				t.Fatal("independent one-pass URL decoding changed")
			}
		})
	}
}
