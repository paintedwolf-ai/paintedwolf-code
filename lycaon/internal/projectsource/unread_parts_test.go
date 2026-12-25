//go:build !race

package projectsource

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/odvcencio/gotreesitter/grammars"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
)

// atEitherSize returns a text as it is, and longer than a repository map reads.
func atEitherSize(text string) []string {
	return []string{text, text + strings.Repeat("\n", repomap.DefaultWalkMaxFileBytes)}
}

// Whatever the language and the size, a file whose tree lacks a part of its
// text is never taken for one whose declarations are all known.
func TestEveryGrammarNamesAFileItReadInPart(t *testing.T) {
	extractor := DefaultDeclarationExtractor()
	broken := []string{
		"function before() {}\nfunction lost(a, = b) {}\nfunction after() {}\n",
		"x = ((((\n}}}} ]]]] <<<< @@@@\n",
		"[a\n{\"b\": \n<c\n",
		"<?php\nfunction lost($a, = ) {}\n",
		"a: b: c\n",
		"<p <b\n",
	}
	seen := map[string]bool{}
	for _, entry := range grammars.AllLanguages() {
		for _, suffix := range entry.Extensions {
			for _, short := range broken {
				rel := "sample" + suffix
				grammar := fileoutline.DeclarationGrammar(t.Context(), rel, []byte(short))
				if grammar == nil || !extractor.Provides(t.Context(), rel, []byte(short)) {
					continue
				}
				texts := atEitherSize(short)
				if seen[grammar.Name] {
					texts = texts[:1]
				}
				for _, text := range texts {
					tree, err := tsparse.Parse(t.Context(), grammar.Language(), []byte(text), tsparse.Analysis)
					if err != nil {
						continue
					}
					faulty := tree.RootNode().HasErrorOrMissing()
					tree.Release()
					if !faulty {
						continue
					}
					seen[grammar.Name] = true
					if got := extractor.ExtractDeclarations(t.Context(), rel, []byte(text)); got.Err == nil || !got.Final {
						t.Errorf("%s: %q of %d bytes counts as read whole", grammar.Name, short, len(text))
					}
				}
			}
		}
	}
	for _, name := range filekind.SupportedLanguages() {
		entry := grammars.DetectLanguageByName(name)
		if len(entry.Extensions) == 0 || seen[name] {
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

// Valid text is never named, also where the grammar is behind its language and
// where the last line has no end.
func TestWholeFilesAreNotNamed(t *testing.T) {
	texts := map[string][]string{
		"a.css": {
			"@layer base.reset { .panel { margin: 0; } }",
			"@container card (width > 40rem) { .panel { margin: 0; } }",
			"@media (400px <= width <= 700px) { .panel { margin: 0; } }",
		},
		"Dockerfile": {"FROM alpine:3.20\nRUN echo hello"},
		"a.html":     {"<h1>Tom & Jerry</h1>\n<script>const a = 1 && 2</script>"},
		"Makefile":   {"all:\n\techo done"},
	}
	for _, root := range []string{"../../../lycaon-den/src", "../../test/fixtures/e2e"} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".css") && !strings.HasPrefix(entry.Name(), "Dockerfile") {
				return err
			}
			source, err := os.ReadFile(path)
			texts[path] = []string{string(source), strings.TrimSpace(string(source))}
			return err
		})
		testutil.FailErr(t, "read the repository's own files", err)
	}
	if len(texts) < 100 {
		t.Fatalf("only %d files", len(texts))
	}
	for path, sources := range texts {
		for _, short := range sources {
			for _, text := range atEitherSize(short) {
				got := DefaultDeclarationExtractor().ExtractDeclarations(t.Context(), path, []byte(text))
				if !got.Supported || got.Err != nil {
					t.Errorf("%s of %d bytes is named: %v", path, len(text), got.Err)
				}
			}
		}
	}
}

// The words of a statement are no name for something that it leaves unnamed.
func TestDeclarationWithoutANameIsNone(t *testing.T) {
	got := DefaultDeclarationExtractor().ExtractDeclarations(t.Context(), "a.sql", []byte("CREATE TABLE (y INT);\nCREATE TABLE kept (y INT);\n"))
	if len(got.Declarations) != 1 || got.Declarations[0].Name != "kept" || got.Err == nil {
		t.Errorf("extraction = %+v, want kept alone, in a file read in part", got)
	}
}
