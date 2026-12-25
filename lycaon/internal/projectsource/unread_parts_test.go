//go:build !race

package projectsource

import (
	"testing"

	"github.com/odvcencio/gotreesitter/grammars"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/tsparse"
)

// Whatever the language, a file whose tree lacks a part of its text is never
// taken for one whose declarations are all known.
func TestEveryGrammarNamesAFileItReadInPart(t *testing.T) {
	extractor := DefaultDeclarationExtractor()
	broken := []string{
		"function before() {}\nfunction lost(a, = b) {}\nfunction after() {}\n",
		"x = ((((\n}}}} ]]]] <<<< @@@@\n",
		"[a\n{\"b\": \n<c\n",
		"<?php\nfunction lost($a, = ) {}\n",
		"kept: 1\nlost: }\n  - [a\n",
	}
	seen := map[string]bool{}
	for _, entry := range grammars.AllLanguages() {
		for _, suffix := range entry.Extensions {
			for _, text := range broken {
				rel, src := "sample"+suffix, []byte(text)
				grammar := fileoutline.DeclarationGrammar(t.Context(), rel, src)
				// Declarations of a page come from its scripts, not from its tree.
				if grammar == nil || filekind.EmbedsScripts(grammar.Name) || !extractor.Provides(t.Context(), rel, src) {
					continue
				}
				tree, err := tsparse.Parse(t.Context(), grammar.Language(), src, tsparse.Analysis)
				if err != nil {
					continue
				}
				faulty := tree.RootNode().HasErrorOrMissing()
				tree.Release()
				if !faulty {
					continue
				}
				seen[grammar.Name] = true
				if got := extractor.ExtractDeclarations(t.Context(), rel, src); got.Err == nil || !got.Final {
					t.Errorf("%s: %q counts as read whole", grammar.Name, text)
				}
			}
		}
	}
	for _, name := range filekind.SupportedLanguages() {
		entry := grammars.DetectLanguageByName(name)
		if len(entry.Extensions) == 0 || seen[name] || filekind.EmbedsScripts(name) {
			continue
		}
		if extractor.Provides(t.Context(), "sample"+entry.Extensions[0], []byte(broken[0])) {
			t.Errorf("no text here is broken for %s", name)
		}
	}
	if len(seen) < 100 {
		t.Errorf("only %d grammars were given a broken file", len(seen))
	}
}

// The words of a statement are no name for something that it leaves unnamed.
func TestDeclarationWithoutANameIsNone(t *testing.T) {
	got := DefaultDeclarationExtractor().ExtractDeclarations(t.Context(), "a.sql", []byte("CREATE TABLE (y INT);\nCREATE TABLE kept (y INT);\n"))
	if len(got.Declarations) != 1 || got.Declarations[0].Name != "kept" || got.Err == nil {
		t.Errorf("extraction = %+v, want kept alone, in a file read in part", got)
	}
}
