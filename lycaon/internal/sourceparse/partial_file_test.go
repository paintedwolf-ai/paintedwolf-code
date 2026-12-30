package sourceparse

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
)

// partialFiles are projects in which one file has a syntax error. Each wanted
// line is a definition that stays, or a call and what it runs.
var partialFiles = []struct {
	name        string
	files       workspace
	definitions []string
	calls       []string
}{
	{
		"python", workspace{
			"broken.py": "def a():\n    return 1\n\ndef b():\n    return a()\n\nx = = lost(\n",
			"use.py":    "from broken import a, lost\ndef c():\n    return a()\ndef d():\n    return lost()\n",
		},
		[]string{"a", "b", "c", "d"},
		[]string{
			"broken.py:5 function broken.py:1",
			"use.py:3 function broken.py:1",
			"use.py:5 origin_left_out",
		},
	},
	{
		"go", workspace{
			"a.go": "package p\n\nfunc A() int { return 1 }\n\nfunc B() int { return A() }\n\nfunc = lost {\n",
			"b.go": "package p\n\nfunc C() int { return A() }\n\nfunc D() int { return lost() }\n",
		},
		[]string{"A", "B", "C", "D"},
		[]string{
			"a.go:5 function a.go:3",
			"b.go:3 function a.go:3",
			"b.go:5 origin_left_out",
		},
	},
	{
		"javascript", workspace{
			"a.js": "export function a() { return 1 }\nfunction b() { return a() }\nlet = = lost(;\n",
			"b.js": "import { a, lost } from './a.js'\nfunction c() { return a() }\nfunction d() { return lost() }\n",
		},
		[]string{"a", "b", "c", "d"},
		[]string{
			"a.js:2 function a.js:1",
			"b.js:2 function a.js:1",
			"b.js:3 origin_left_out",
		},
	},
}

func TestSyntaxErrorTakesOnlyWhatItHolds(t *testing.T) {
	t.Parallel()
	for _, tc := range partialFiles {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			snap := loadTables(t, tc.files, "definitions")
			var names []string
			cols := schemaCols(t, "definitions")
			for _, row := range snap.Tables["definitions"] {
				if reqString(t, row, cols, "kind") != "module" {
					names = append(names, reqString(t, row, cols, "name"))
				}
			}
			slices.Sort(names)
			if !slices.Equal(names, tc.definitions) {
				t.Errorf("definitions %q, want %q", names, tc.definitions)
			}
			if got := callTargets(t, tc.files); !slices.Equal(got, tc.calls) {
				t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tc.calls, "\n"))
			}
			assertDocAndSummaryParity(t, tc.name, tc.files)
		})
	}
}

// An error added to a file can take calls away. It never makes one run
// something else.
func TestSyntaxErrorNeverChangesACall(t *testing.T) {
	t.Parallel()
	sources := callSources(t)
	for _, lang := range filekind.SupportedLanguages() {
		t.Run(lang, func(t *testing.T) {
			t.Parallel()
			for _, s := range sources[lang] {
				whole := boundCalls(t, s.path, s.text)
				if len(whole) == 0 {
					continue
				}
				for _, broken := range grammar.Breaks(lang, s.text) {
					now := boundCalls(t, s.path, broken.Text)
					for at, was := range whole {
						start, kept := broken.Now(at, at+1)
						if !kept {
							continue
						}
						for _, name := range now[start] {
							if !slices.Contains(was, name) {
								t.Fatalf("%s: the call at %d runs %q and not %q\n%s", s.name, start, name, was, broken.Text)
							}
						}
					}
				}
			}
		})
	}
}

// boundCalls lists what the bound calls that start at a byte run.
func boundCalls(t *testing.T, path, text string) map[int][]string {
	t.Helper()
	snap := loadTables(t, workspace{path: text}, "calls", "nodes")
	starts := map[string]int{}
	cols := schemaCols(t, "nodes")
	for _, row := range snap.Tables["nodes"] {
		starts[reqString(t, row, cols, "id")] = int(reqInt64(t, row, cols, "start_byte"))
	}
	out := map[int][]string{}
	cols = schemaCols(t, "calls")
	for _, row := range snap.Tables["calls"] {
		callee := reqString(t, row, cols, "callee")
		start := starts[reqString(t, row, cols, "site_id")]
		out[start] = append(out[start], callee[strings.LastIndexByte(callee, '.')+1:])
	}
	return out
}
