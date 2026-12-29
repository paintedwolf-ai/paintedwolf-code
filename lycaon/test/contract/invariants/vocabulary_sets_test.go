package invariants_test

import (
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
	for _, tree := range []string{"docs/openapi", "docs/openapi.yaml", "lycaon-den/src", "lycaon-den/shared", "lycaon/config", "schemas", "scripts"} {
		from := source.Path(tree)
		contractcheck.FailErr(t, "link "+tree, filepath.WalkDir(from, func(file string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(from, file)
			if err != nil {
				return err
			}
			to := filepath.Join(root, filepath.FromSlash(tree), rel)
			if entry.IsDir() {
				return os.MkdirAll(to, 0o755)
			}
			if !entry.Type().IsRegular() || filepath.Ext(file) == ".go" {
				return nil
			}
			return linkOrCopy(file, to)
		}))
	}
	for rel, text := range files {
		to := filepath.Join(root, filepath.FromSlash(rel))
		contractcheck.FailErr(t, "create the folder of "+rel, os.MkdirAll(filepath.Dir(to), 0o755))
		contractcheck.FailErr(t, "write "+rel, os.WriteFile(to, []byte(text), 0o600))
	}
	corpus := invariants.LoadFixture(root)
	t.Cleanup(func() { contractcheck.FailErr(t, "close the copy", corpus.Close()) })
	return corpus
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
