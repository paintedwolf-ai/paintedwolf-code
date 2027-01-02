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
			// Inside the open method, two() followed by a block is a call.
			"a.ts", "class Whole {\n  one() {\n    if (x) {\n  }\n  two() { return 2; }\n}\nfunction after() {}\n",
			[]string{"Whole", "one", "after"}, nil,
		},
		"Go with an argument list just opened": {
			"a.go", "package p\n\nfunc before() {}\n\nfunc open() {\n\trun(value, \n}\n\nfunc after() {}\n",
			[]string{"before", "after"}, nil,
		},
		"SQL column option that the grammar does not know": {
			"a.sql", "CREATE TABLE whole (\n  id INTEGER PRIMARY KEY AUTOINCREMENT\n);\n\nCREATE VIEW IF NOT EXISTS later AS SELECT 1;\n",
			[]string{"whole"}, []string{"IF"},
		},
		"C++ references in a header read as C": {
			"a.h", "static bool whole(const Ref &left, const Ref &right) {\n  return true;\n}\n",
			[]string{"whole"}, nil,
		},
		"Rust signature without a body": {
			"a.rs", "trait Whole {\n    fn broken(a: u8, ;\n    fn after();\n}\n",
			[]string{"after"}, []string{"broken"},
		},
		"Rust body": {
			"a.rs", "fn before() {}\n\nfn broken() { let = ; }\n\nfn after() {}\n",
			[]string{"before", "broken", "after"}, nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			outcome, doc := DocumentTags(t.Context(), tc.file, []byte(tc.source), filekind.GrammarForPath(tc.file))
			if doc == nil {
				t.Fatalf("analysis failed: %v", outcome.Failure)
			}
			defer doc.Release()
			if !doc.Tree.RootNode().HasErrorOrMissing() {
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
