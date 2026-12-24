package sourcenav

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/pkg/api"
)

// In every language with calls, an edit inside one of a file's functions names
// that function and no other.
func TestAnEditNamesTheFunctionItChanged(t *testing.T) {
	elsewhere := map[string]string{
		"commonlisp": "the sample's functions are local to an expression, which an outline does not name",
		"scheme":     "the sample's functions are local to an expression, which an outline does not name",
		"vue":        "an outline of a page names its markup",
	}
	for _, lang := range filekind.SupportedLanguages() {
		if _, ok := elsewhere[lang]; ok || !graph.ListsCalls(lang) {
			continue
		}
		t.Run(lang, func(t *testing.T) {
			sample, ok := grammar.Editable[lang]
			if !ok {
				t.Fatal("no sample")
			}
			at := strings.Index(sample.Text, "old")
			before := sample.Text[:at] + strings.Replace(sample.Text[at:], "1", "9", 1)
			got := changedFunctions(t.Context(), api.FileEditSnapshot{Path: sample.Path, Before: &before, After: sample.Text})
			want := changedFunction{name: "old", line: 1 + strings.Count(sample.Text[:at], "\n")}
			if !slices.Equal(got, []changedFunction{want}) {
				t.Fatalf("changed = %+v, want %+v", got, want)
			}
		})
	}
}

func TestChangedFunctionsAreToldFromMovedAndNewOnes(t *testing.T) {
	const two = "package a\n\nfunc A() { x() }\n\nfunc B() { y() }\n"
	for _, tc := range []struct {
		name, path, before, after string
		deleted                   bool
		want                      []changedFunction
	}{
		{name: "moved", path: "a.go", before: two, after: "package a\n\nfunc B() { y() }\n\n// A now comes last.\nfunc A() { x() }\n"},
		{name: "new", path: "a.go", before: two, after: two + "\nfunc C() { A() }\n"},
		{name: "removed", path: "a.go", before: two, after: "package a\n\nfunc B() { y() }\n", want: []changedFunction{{name: "A"}}},
		{name: "renamed", path: "a.go", before: two, after: strings.Replace(two, "A()", "Z()", 1), want: []changedFunction{{name: "A"}}},
		{name: "file deleted", path: "a.go", before: two, deleted: true, want: []changedFunction{{name: "A"}, {name: "B"}}},
		{name: "changed and moved", path: "a.go", before: two, after: "package a\n\nfunc B() { y() }\n\nfunc A() { z() }\n", want: []changedFunction{{name: "A", line: 5}}},
		{
			name: "one of two with a name", path: "A.java",
			before: "class A {\n void f(int a) { x(); }\n void f(String a) { y(); }\n}\n",
			after:  "class A {\n void f(int a) { x(); }\n void f(String a) { z(); }\n}\n",
			want:   []changedFunction{{name: "f", line: 3}},
		},
		{
			name: "new one of a name", path: "A.java",
			before: "class A {\n void f(int a) { x(); }\n}\n",
			after:  "class A {\n void f(String a) { z(); }\n void f(int a) { x(); }\n}\n",
		},
		{
			name: "inside another", path: "a.py",
			before: "def outer():\n    def inner():\n        return 1\n    return inner()\n",
			after:  "def outer():\n    def inner():\n        return 2\n    return inner()\n",
			want:   []changedFunction{{name: "inner", line: 2}},
		},
		{name: "missing beside a syntax error", path: "a.go", before: two, after: "package a\n\nvar =\n\nfunc B() { y() }\n"},
		{name: "changed beside a syntax error", path: "a.go", before: two, after: "package a\n\nfunc A() { z() }\n\nfunc B() { y() }\n\nvar =\n", want: []changedFunction{{name: "A", line: 3}}},
		{name: "no code", path: "notes.unknown", before: "a", after: "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := changedFunctions(t.Context(), api.FileEditSnapshot{Path: tc.path, Before: &tc.before, After: tc.after, Deleted: tc.deleted})
			if !slices.Equal(got, tc.want) {
				t.Fatalf("changed = %+v, want %+v", got, tc.want)
			}
		})
	}
	if got := changedFunctions(t.Context(), api.FileEditSnapshot{Path: "a.go", After: two}); len(got) > 0 {
		t.Fatalf("a new file changed %+v", got)
	}
}
