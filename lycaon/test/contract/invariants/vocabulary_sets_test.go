package invariants_test

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/vocabsets"
)

// The vocabulary rules compare sets across the whole repository, so their
// control is the repository itself, which TestInvariants evaluates. Their
// failing example puts seeded files beside its documents, frontend and scripts.
// Go tables are left out.
func TestVocabularySets(t *testing.T) {
	shared, err := invariants.Shared()
	contractcheck.FailErr(t, "load the repository", err)
	const policy = "lycaon/config/packs/painted-wolf/platform/policy/EXAMPLE_REFUSED.yaml"
	literals := repositoryWith(t, shared, map[string]string{
		"scripts/example_buttons.py": "BUTTONS = (\"left\", \"right\")\nPOINTER = (\"left\", \"middle\", \"right\", \"wheel\")\n",
		"scripts/example_paint.py":   "COLORS = (\"amber\", \"teal\", \"violet\")\n",
		"scripts/example_theme.py":   "\nCOLORS = (\"amber\", \"teal\", \"violet\")\n",
	})
	// An undeclared policy stops the literal rules from loading.
	policies := repositoryWith(t, shared, map[string]string{
		policy: `spec_version: "1.0"
id: EXAMPLE_REFUSED
kind: policy
on: tool.rejected
selector: {tools: [no_such_tool]}
requires_facts: [paintedwolf.rejection_code, paintedwolf.rejection_code]
when: paintedwolf.rejection_code == "EXAMPLE_REFUSED"
effect: block
message: The example was refused
`,
	})
	for _, tc := range []struct {
		seeded     *invariants.Corpus
		rule, file string
		line       int
		key        string
		count      int // zero where the rule also reports the missing Go tables
	}{
		{policies, "policy-selectors-follow-tool-schemas", policy, 5, policy + ":no_such_tool", 1},
		{policies, "policy-dependencies-follow-compiled-reads", policy, 6, policy + ":paintedwolf.rejection_code", 1},
		{literals, "literal-sets-do-not-copy-declared-vocabularies", "scripts/example_buttons.py", 1, `"scripts/example_buttons.py" "=BUTTONS/tuple" "tuple" "BrowserButton" ["left" "right"]`, 0},
		{literals, "literal-sets-do-not-pad-declared-vocabularies", "scripts/example_buttons.py", 2, `"scripts/example_buttons.py" "=POINTER/tuple" "tuple" "BrowserButton" ["left" "middle" "right" "wheel"]`, 0},
		{literals, "literal-sets-do-not-duplicate-across-files", "scripts/example_paint.py", 1, `["amber" "teal" "violet"] at ["\"scripts/example_paint.py\" \"=COLORS/tuple\" \"tuple\"" "\"scripts/example_theme.py\" \"=COLORS/tuple\" \"tuple\""]`, 0},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			rule := invariantstest.Rule(t, vocabsets.Family, tc.rule)
			result := invariants.Evaluate(tc.seeded, invariantstest.Bare(rule))
			invariantstest.Expect(t, result, invariantstest.Violates, tc.count)
			invariantstest.ExpectSite(t, result.Violations, tc.file, tc.line, 0, invariants.ID{Call: "check", Finding: "violation", Key: tc.key})
		})
	}
}

var vocabularyTrees = []string{
	"docs/openapi",
	"docs/openapi.yaml",
	"lycaon-den/src",
	"lycaon-den/shared",
	"lycaon/config",
	"schemas",
	"scripts",
}

// repositoryWith returns a corpus over the repository's documents, frontend and
// scripts, with extra files and an empty package for each generated vocabulary.
func repositoryWith(t *testing.T, source *invariants.Corpus, extra map[string]string) *invariants.Corpus {
	t.Helper()
	files := map[string]string{
		"lycaon/go.mod":         invariantstest.FixtureModule,
		"lycaon/cmd/run.go":     "package cmd\n",
		"lycaon/config/load.go": "package config\n",
		"lycaon/internal/in.go": "package internal\n",
		"lycaon/test/t.go":      "package test\n",
	}
	for _, vocab := range invariants.Vocabularies(source).All() {
		if vocab.GoPackage != "" {
			files["lycaon/"+vocab.GoPackage+"/vocabulary.go"] = "package vocabulary\n"
		}
	}
	maps.Copy(files, extra)
	root := t.TempDir()
	stageRepositoryFiles(t, source.Path, root, files)
	corpus := invariants.LoadFixture(root)
	t.Cleanup(func() { contractcheck.FailErr(t, "close the copy", corpus.Close()) })
	return corpus
}

func stageRepositoryFiles(t *testing.T, sourcePath func(string) string, root string, files map[string]string) {
	t.Helper()
	overlaid := make(map[string]struct{}, len(files))
	for rel := range files {
		overlaid[filepath.Clean(filepath.Join(root, filepath.FromSlash(rel)))] = struct{}{}
	}
	for _, tree := range vocabularyTrees {
		from := sourcePath(tree)
		contractcheck.FailErr(t, "link "+tree, filepath.WalkDir(from, func(file string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(from, file)
			if err != nil {
				return err
			}
			to := filepath.Clean(filepath.Join(root, filepath.FromSlash(tree), rel))
			if entry.IsDir() {
				return os.MkdirAll(to, 0o755)
			}
			if !entry.Type().IsRegular() || filepath.Ext(file) == ".go" {
				return nil
			}
			if _, skip := overlaid[to]; skip {
				return nil
			}
			return linkOrCopy(file, to)
		}))
	}
	for rel, text := range files {
		to := filepath.Clean(filepath.Join(root, filepath.FromSlash(rel)))
		contractcheck.FailErr(t, "create the folder of "+rel, os.MkdirAll(filepath.Dir(to), 0o755))
		contractcheck.FailErr(t, "write "+rel, writeFreshFile(to, []byte(text), 0o600))
	}
}

// writeFreshFile removes any preexisting entry at path before creating a new
// file exclusively so it never overwrites a shared hard-linked inode.
func writeFreshFile(path string, data []byte, perm fs.FileMode) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

// linkOrCopy copies when the temporary directory is on another file system.
func linkOrCopy(from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	if os.Link(from, to) == nil {
		return nil
	}
	data, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return os.WriteFile(to, data, 0o600)
}

func TestStageRepositoryFilesPreservesSourceOnOverlay(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	srcRoot := filepath.Join(base, "source")
	dstRoot := filepath.Join(base, "staged")

	sourceFiles := map[string]string{
		"docs/openapi/vocab.yaml":     "name: Keep\n",
		"docs/openapi.yaml":           "openapi: 3.1.0\n",
		"lycaon-den/src/app.ts":       "export const ok = true;\n",
		"lycaon-den/shared/types.ts":  "export type T = string;\n",
		"lycaon/config/sentinel.yaml": "origin: source\n",
		"schemas/schema.json":         "{}\n",
		"scripts/sentinel.py":         "ORIGIN = 'source'\n",
	}
	for rel, text := range sourceFiles {
		full := filepath.Join(srcRoot, filepath.FromSlash(rel))
		contractcheck.FailErr(t, "create source dir for "+rel, os.MkdirAll(filepath.Dir(full), 0o755))
		contractcheck.FailErr(t, "write source sentinel "+rel, os.WriteFile(full, []byte(text), 0o600))
	}

	overlays := map[string]string{
		"docs/openapi.yaml":             "openapi: overlaid\n",
		"scripts/sentinel.py":           "ORIGIN = 'overlaid'\n",
		"lycaon/config/./sentinel.yaml": "origin: overlaid\n",
	}
	stageRepositoryFiles(t, func(rel string) string {
		return filepath.Join(srcRoot, filepath.FromSlash(rel))
	}, dstRoot, overlays)

	// Confirm same-volume hardlinking ran on a non-overlaid regular file.
	keptSrc := filepath.Join(srcRoot, "docs", "openapi", "vocab.yaml")
	keptDst := filepath.Join(dstRoot, "docs", "openapi", "vocab.yaml")
	keptSrcInfo, err := os.Stat(keptSrc)
	contractcheck.FailErr(t, "stat kept source file", err)
	keptDstInfo, err := os.Stat(keptDst)
	contractcheck.FailErr(t, "stat kept staged file", err)
	if !os.SameFile(keptSrcInfo, keptDstInfo) {
		t.Fatalf("non-overlaid same-volume file %q and %q were not hard-linked", keptSrc, keptDst)
	}

	for _, tc := range []struct {
		rel      string
		wantSrc  string
		wantDest string
	}{
		{"docs/openapi.yaml", "openapi: 3.1.0\n", "openapi: overlaid\n"},
		{"scripts/sentinel.py", "ORIGIN = 'source'\n", "ORIGIN = 'overlaid'\n"},
		{"lycaon/config/sentinel.yaml", "origin: source\n", "origin: overlaid\n"},
	} {
		srcFile := filepath.Join(srcRoot, filepath.FromSlash(tc.rel))
		dstFile := filepath.Join(dstRoot, filepath.FromSlash(tc.rel))

		gotSrc, err := os.ReadFile(srcFile)
		contractcheck.FailErr(t, "read source "+tc.rel, err)
		if string(gotSrc) != tc.wantSrc {
			t.Fatalf("source %s was mutated: got %q want %q", tc.rel, string(gotSrc), tc.wantSrc)
		}

		gotDst, err := os.ReadFile(dstFile)
		contractcheck.FailErr(t, "read staged "+tc.rel, err)
		if string(gotDst) != tc.wantDest {
			t.Fatalf("staged %s = %q want %q", tc.rel, string(gotDst), tc.wantDest)
		}

		srcInfo, err := os.Stat(srcFile)
		contractcheck.FailErr(t, "stat source "+tc.rel, err)
		dstInfo, err := os.Stat(dstFile)
		contractcheck.FailErr(t, "stat staged "+tc.rel, err)
		if os.SameFile(srcInfo, dstInfo) {
			t.Fatalf("overlaid %s still shares an inode with source", tc.rel)
		}
	}

	// Verify writeFreshFile also breaks an existing hard link rather than
	// mutating the shared inode.
	orig := filepath.Join(base, "orig.txt")
	alias := filepath.Join(base, "alias.txt")
	contractcheck.FailErr(t, "write original file", os.WriteFile(orig, []byte("original"), 0o600))
	contractcheck.FailErr(t, "create same-volume hard link", os.Link(orig, alias))
	contractcheck.FailErr(t, "replace hard link with fresh file", writeFreshFile(alias, []byte("replaced"), 0o600))

	gotOrig, err := os.ReadFile(orig)
	contractcheck.FailErr(t, "read original after fresh replace", err)
	if string(gotOrig) != "original" {
		t.Fatalf("original file mutated through hard link: got %q want %q", string(gotOrig), "original")
	}
	gotAlias, err := os.ReadFile(alias)
	contractcheck.FailErr(t, "read replaced alias", err)
	if string(gotAlias) != "replaced" {
		t.Fatalf("replaced alias = %q want %q", string(gotAlias), "replaced")
	}
	origInfo, err := os.Stat(orig)
	contractcheck.FailErr(t, "stat original", err)
	aliasInfo, err := os.Stat(alias)
	contractcheck.FailErr(t, "stat replaced alias", err)
	if os.SameFile(origInfo, aliasInfo) {
		t.Fatal("writeFreshFile left alias sharing an inode with original")
	}
}
