package relation

import "testing"

// A prefix matches exactly the paths SQLite's built-in LIKE prefix||'%'
// matches: ASCII letters fold on both sides, nothing else does, and _ is any one
// character.
func TestMatchesPrefixReadsPathsAsLikeDoes(t *testing.T) {
	for _, test := range []struct {
		path, prefix string
		want         bool
	}{
		{"In/a.go", "in/", true},
		{"in/a.go", "IN/", true},
		{"v4/core/x.ts", "v4/core/", true},
		{"v4/core", "v4/core/", false},
		{"v4/cored/x.ts", "v4/core/", false},
		{"Ä/a.go", "ä/", false},
		{"a.go", "a.go", true},
		{"a_b/c.go", "a_b/", true},
		{"aXb/c.go", "a_b/", true},
		{"aÄb/c.go", "a_b/", true},
		{"a_b/c.go", "aXb/", false},
		{"ab/c.go", "a_b/", false},
		{"a", "a_", false},
	} {
		if got := MatchesPrefix(test.path, test.prefix); got != test.want {
			t.Errorf("MatchesPrefix(%q, %q) = %t, want %t", test.path, test.prefix, got, test.want)
		}
	}
}
