package projectsource

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/tsparse/tsparsetest"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/odvcencio/gotreesitter/grammars"
)

// scriptHosts are the files that hold scripts: each writes a script of the
// language that the attribute names. An empty attribute is the host's default.
var scriptHosts = map[string]struct{ file, undeclared, format string }{
	"html":   {"a.html", "a.js", "<?xml version=\"1.0\"?>\n<?php $a > 1 ?>\n<h1>Title</h1>\n<p>function guessed() {}</p>\n<script%s>%s</script>\n"},
	"vue":    {"A.vue", "a.js", "<template><p>function guessed() {}</p></template>\n<script%s>%s</script>\n"},
	"svelte": {"A.svelte", "a.js", "{#snippet row()}<p>const guessed = 1</p>{/snippet}\n<script%s>%s</script>\n"},
	"astro":  {"a.astro", "a.ts", "<p>function guessed() {}</p>\n<script%s>%s</script>\n"},
}

func declaredIn(t *testing.T, file, source string) (declindex.DeclarationExtraction, []declindex.ExtractedDeclaration) {
	t.Helper()
	got := DefaultDeclarationExtractor().ExtractDeclarations(t.Context(), file, []byte(source))
	declarations := slices.Clone(got.Declarations)
	for i := range declarations {
		declarations[i].Ordinal = 0
	}
	return got, declarations
}

// A page declares what its markup and each script declare on their own, however
// large it is, and the page and its script are each parsed once.
func TestPagesDeclareTheirMarkupAndTheirScripts(t *testing.T) {
	for _, entry := range grammars.AllLanguages() {
		if _, ok := scriptHosts[entry.Name]; filekind.EmbedsScripts(entry.Name) != ok {
			t.Errorf("%s holds scripts: %t, and has a sample: %t", entry.Name, !ok, ok)
		}
	}
	code := map[string]string{
		"a.js":  "\nfunction go() {}\nconst limit = 8\nconst run = () => 1\nclass Box { open() {} }\n",
		"a.ts":  "\ninterface Shape { x: number }\nfunction go(): void {}\ntype Name = string\nconst limit = 1\n",
		"a.tsx": "\nfunction Card() { return <b>x</b> }\n",
	}
	padding := strings.Repeat("<!-- padding -->\n", 20_000)
	for host, form := range scriptHosts {
		for attribute, file := range map[string]string{"": form.undeclared, ` lang="ts"`: "a.ts", ` lang="js"`: "a.js", ` lang="tsx"`: "a.tsx"} {
			for size, rest := range map[string]string{"small": "", "large": padding} {
				t.Run(host+attribute+"/"+size, func(t *testing.T) {
					page := fmt.Sprintf(form.format, attribute, code[file])
					before, _, _ := strings.Cut(page, code[file])
					above := strings.Count(before, "\n")
					_, script := declaredIn(t, file, code[file])
					if len(script) == 0 {
						t.Fatal("the script declares nothing")
					}
					for i := range script {
						script[i].Line += above
					}
					_, want := declaredIn(t, form.file, fmt.Sprintf(form.format, attribute, strings.Repeat("\n", strings.Count(code[file], "\n"))))
					want = append(want, script...)

					operation := uuid.NewString()
					got := DefaultDeclarationExtractor().ExtractDeclarations(workcount.Operation(t.Context(), operation), form.file, []byte(page+rest))
					for i := range got.Declarations {
						got.Declarations[i].Ordinal = 0
					}
					if got.Err != nil || !slices.Equal(got.Declarations, want) {
						t.Errorf("declares %+v (%v), want %+v", got.Declarations, got.Err, want)
					}
					if n := tsparsetest.Total(operation); n != 2 {
						t.Errorf("parsed %d times, want the page and its script once", n)
					}
				})
			}
		}
	}
}

// Astro front matter is a script without an element.
func TestFrontMatterDeclares(t *testing.T) {
	got, declarations := declaredIn(t, "a.astro", "---\nfunction title(): string { return 'x' }\n---\n<script>\nfunction go() {}\n</script>\n")
	want := []declindex.ExtractedDeclaration{{Name: "title", Kind: "function", Line: 2}, {Name: "go", Kind: "function", Line: 5}}
	if got.Err != nil || !slices.Equal(declarations, want) {
		t.Errorf("declares %+v (%v), want %+v", declarations, got.Err, want)
	}
}

// A script that is broken or that no grammar reads makes the file incomplete
// and takes nothing from the others. Data is no script.
func TestUnreadScriptsLeaveTheRest(t *testing.T) {
	const whole = "<script>\nfunction whole() {}\n</script>\n"
	for name, tc := range map[string]struct {
		text       string
		incomplete bool
	}{
		"broken":           {"<script>\nlet = = lost(;\n</script>\n", true},
		"past the memory":  {"<script>\nfunction lost(" + strings.Repeat("=", 6000) + "\n</script>\n", true},
		"other language":   {"<script lang=\"coffee\">\nf = -> 1\n</script>\n", true},
		"unknown type":     {"<script type=\"text/x-other\">f</script>\n", true},
		"beyond the limit": {strings.Repeat("<script>1</script>\n", 300), true},
		"data":             {"<script type=\"application/ld+json\">{\"a\": 1}</script>\n", false},
		"blank":            {"<script>\n</script>\n", false},
	} {
		for host, form := range scriptHosts {
			t.Run(host+"/"+name, func(t *testing.T) {
				got, declarations := declaredIn(t, form.file, whole+tc.text)
				if !slices.ContainsFunc(declarations, func(d declindex.ExtractedDeclaration) bool { return d.Name == "whole" && d.Line == 2 }) {
					t.Errorf("lost the whole script: %+v", declarations)
				}
				if (got.Err != nil) != tc.incomplete || got.Final != tc.incomplete {
					t.Errorf("incomplete: %v, want %t", got.Err, tc.incomplete)
				}
			})
		}
	}
}
