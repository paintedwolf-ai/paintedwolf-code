//go:build !race

package projectsource

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/odvcencio/gotreesitter/grammars"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
)

// atEitherSize returns a text as it is, and longer than a repository map reads.
func atEitherSize(text string) []string {
	return []string{text, text + strings.Repeat("\n", repomap.DefaultWalkMaxFileBytes)}
}

// Whatever the language and the size, a file whose tree lacks a part of its
// text is never taken for one whose declarations are all known, nor for one
// whose syntax is clean.
func TestEveryGrammarNamesAFileItReadInPart(t *testing.T) {
	t.Parallel()
	extractor := DefaultDeclarationExtractor()
	broken := []string{
		"function before() {}\nfunction lost(a, = b) {}\nfunction after() {}\n",
		"x = ((((\n}}}} ]]]] <<<< @@@@\n",
		"[a\n{\"b\": \n<c\n",
		"<?php\nfunction lost($a, = ) {}\n",
		"a: b: c\n",
		"<p <b\n",
	}
	files := map[string]string{}
	for _, entry := range grammars.AllLanguages() {
		for _, suffix := range entry.Extensions {
			rel := "sample" + suffix
			if grammar := fileoutline.DeclarationGrammar(t.Context(), rel, []byte(broken[0])); grammar != nil && extractor.Provides(t.Context(), rel, []byte(broken[0])) {
				files[grammar.Name] = rel
			}
		}
	}
	if len(files) < 100 {
		t.Errorf("only %d grammars were given a broken file", len(files))
	}
	for name, rel := range files {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			seen := false
			for _, short := range broken {
				grammar := fileoutline.DeclarationGrammar(t.Context(), rel, []byte(short))
				if grammar == nil || grammar.Name != name {
					continue
				}
				tree, err := tsparse.Parse(t.Context(), grammar.Language(), []byte(short), tsparse.Analysis)
				if err != nil {
					continue
				}
				faulty := tree.RootNode().HasErrorOrMissing()
				tree.Release()
				if !faulty {
					continue
				}
				got, doc := repomap.DocumentTags(t.Context(), rel, []byte(short), grammar)
				doc.Release()
				if got.Health.Status == syntaxhealth.StatusClean {
					t.Errorf("%q has clean syntax", short)
				}
				texts := atEitherSize(short)
				if seen {
					texts = texts[:1]
				}
				seen = true
				for _, text := range texts {
					if got := extractor.ExtractDeclarations(t.Context(), rel, []byte(text)); got.Err == nil || len(text) == len(short) && !got.Final {
						t.Errorf("%q of %d bytes counts as read whole: %v", short, len(text), got.Err)
					}
				}
			}
			if !seen && slices.Contains(filekind.SupportedLanguages(), name) {
				t.Error("no text here is broken")
			}
		})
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
		"a.html": {
			"<p>A &<b>x</b> && 1&2 &# &#xg &#x; &#X; &#x1f; &amp;&#38; &</p>",
			"<p>&#x</p>",
			"<h1>Tom & Jerry</h1>\n<script>const a = 1 && 2</script>",
			"<?xml version=\"1.0\"?>\n<!-- a <?b --><p>" + strings.Repeat("one & two ", 600) + "</p>",
			"<script>const tag = \"<?\"</script>\n<a href=\"?a=1 & b\">x</a>\n<style>a::before { content: \"<?\" }</style>",
			"<script type=\"text/babel\">const a = <b>x</b></script>",
			"<script type=\"text/ng-template\"><b>{{ x }}</b></script>\n<script type=\"x-shader/x-vertex\">void main() {}</script>",
		},
		"A.vue":    {"<script lang=\"jsx\">\nconst a = <b>x</b>\n</script>"},
		"Makefile": {"all:\n\techo done"},
	}
	for _, root := range []string{"../../../lycaon-den/src", "../../test/fixtures/e2e"} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".css") && entry.Name() != "Dockerfile" {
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
