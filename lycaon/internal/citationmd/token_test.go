package citationmd

import (
	"reflect"
	"testing"
)

// TestTokenParsesBackToItsCitation: every citation the grammar can write parses
// back from its Token. The grammar cannot write a handle with a path that needs
// quoting and no coordinate: after a handle, a quoted string is an excerpt.
func TestTokenParsesBackToItsCitation(t *testing.T) {
	t.Parallel()
	opts := Options{KnownPath: func(string) bool { return true }}
	for _, handle := range []string{"", "read#1"} {
		for _, path := range []string{"", "src/target.go", "docs/a b.md"} {
			for _, line := range []int{0, 2} {
				for _, excerpt := range []string{"", "func Run()"} {
					want := Citation{Handle: handle, Path: path, Line: line, Excerpt: excerpt}
					if (handle == "" && path == "") || (handle != "" && path != "" && line == 0 && !validBarePath(path)) {
						continue
					}
					token := want.Token()
					if got := citations(Parse("["+token+"]", opts)); !reflect.DeepEqual(got, []Citation{want}) {
						t.Errorf("Token %q parses to %+v, want %+v", token, got, want)
					}
				}
			}
		}
	}
}
