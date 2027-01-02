package citationmd

import (
	"reflect"
	"strings"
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

// TestEverySpellingOfACitationLeavesTheNarrative: a correction may write a reference
// as the host displays it or as a record, and only the words around it are pinned.
func TestEverySpellingOfACitationLeavesTheNarrative(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"conf/app_secrets.yml", "docs/a b.md", "pkg/__init__.py", "a*b[c].go", "设计_稿.md"} {
		opts := Options{KnownPath: func(name string) bool { return name == path }}
		narrative := func(reference string) string {
			return Narrative(Parse("The limit is set "+reference+" at start.", opts))
		}
		want := narrative("")
		for _, reference := range []string{
			"[read#1]", "[read#1:3-14]", FileLink(path, 0, 0), FileLink(path, 3, 0), FileLink(path, 3, 14),
			"[" + Citation{Path: path}.Token() + "]", "[" + Citation{Path: path, Line: 3, EndLine: 14}.Token() + "]",
		} {
			if got := narrative(reference); got != want {
				t.Errorf("%s leaves %q, want %q", reference, got, want)
			}
		}
		if got := narrative("[elsewhere](<" + path + ">)"); got == want {
			t.Errorf("a label that says something else is gone: %q", got)
		}
	}
}

// TestFileLinkSpellsAUsableName: text copied out of a displayed link names the file.
func TestFileLinkSpellsAUsableName(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"conf/app_secrets.yml", "a_b__c_d.go", "设计_稿.md"} {
		if label, _, _ := strings.Cut(strings.TrimPrefix(FileLink(path, 0, 0), "["), "]"); label != path {
			t.Errorf("label of %q is %q", path, label)
		}
	}
}
