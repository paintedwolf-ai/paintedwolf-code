package repomap

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
)

// One wrong place takes away what stands in it, not the rest of the file.
func TestBrokenFileKeepsWhatWasRecognized(t *testing.T) {
	for name, tc := range map[string]struct {
		file, source  string
		keeps, misses []string
	}{
		"Go body": {
			"a.go", "package p\n\nfunc before() {}\n\nfunc broken() {\n\tx := = 1\n}\n\nfunc after() {}\n",
			[]string{"before", "broken", "after"}, nil,
		},
		"Go header": {
			"a.go", "package p\n\nfunc before() {}\n\nfunc broken(a int, = b) {}\n\nfunc after() {}\n",
			[]string{"before", "after"}, []string{"broken"},
		},
		"TypeScript body": {
			"a.ts", "class Whole { one() { return 1; } two() { return = ; } three() {} }\nfunction after() {}\n",
			[]string{"Whole", "one", "two", "three", "after"}, nil,
		},
		"Java body": {
			"A.java", "class Whole {\n  void one() {}\n  void two() { int x = = 1; }\n  void three() {}\n}\n",
			[]string{"Whole", "one", "two", "three"}, nil,
		},
		"Python header": {
			"a.py", "def before():\n    pass\n\ndef broken(a, = b):\n    pass\n\ndef after():\n    pass\n",
			[]string{"before", "after"}, []string{"broken"},
		},
		"JavaScript with a brace missing": {
			"a.js", "function before() {}\n\nfunction open() {\n  move();\n\nfunction after() {}\n",
			[]string{"before", "after"}, nil,
		},
		"TypeScript with a block just opened": {
			"a.ts", "class Whole {\n  one() {\n    if (x) {\n  }\n  two() { return 2; }\n}\nfunction after() {}\n",
			[]string{"two", "after"}, nil,
		},
		"Go with an argument list just opened": {
			"a.go", "package p\n\nfunc before() {}\n\nfunc open() {\n\trun(value, \n}\n\nfunc after() {}\n",
			[]string{"before", "after"}, nil,
		},
		"Rust body": {
			"a.rs", "fn before() {}\n\nfn broken() { let = ; }\n\nfn after() {}\n",
			[]string{"before", "broken", "after"}, nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			outcome, tree := DocumentTags(t.Context(), tc.file, []byte(tc.source), *filekind.GrammarForPath(tc.file))
			if tree == nil {
				t.Fatalf("analysis failed: %v", outcome.Failure)
			}
			defer tree.Release()
			if !tree.RootNode().HasErrorOrMissing() {
				t.Fatal("the source must have a parse error")
			}
			var names []string
			for _, span := range outcome.Definitions {
				names = append(names, span.Name)
			}
			for _, want := range tc.keeps {
				if !slices.Contains(names, want) {
					t.Errorf("%q is missing from %q", want, names)
				}
			}
			for _, refused := range tc.misses {
				if slices.Contains(names, refused) {
					t.Errorf("%q counts in %q although its header is broken", refused, names)
				}
			}
		})
	}
}
