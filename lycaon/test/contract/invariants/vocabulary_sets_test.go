package invariants_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/vocabsets"
)

// The vocabulary rules compare sets across the whole repository, so their
// control is the repository itself and their failing example adds files to a
// copy of it.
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
	}{
		{policies, "policy-selectors-follow-tool-schemas", policy, 5, policy + ":no_such_tool"},
		{policies, "policy-dependencies-follow-compiled-reads", policy, 6, policy + ":paintedwolf.rejection_code"},
		{literals, "literal-sets-do-not-copy-declared-vocabularies", "scripts/example_buttons.py", 1, `"scripts/example_buttons.py" "=BUTTONS/tuple" "tuple" "BrowserButton" ["left" "right"]`},
		{literals, "literal-sets-do-not-pad-declared-vocabularies", "scripts/example_buttons.py", 2, `"scripts/example_buttons.py" "=POINTER/tuple" "tuple" "BrowserButton" ["left" "middle" "right" "wheel"]`},
		{literals, "literal-sets-do-not-duplicate-across-files", "scripts/example_paint.py", 1, `["amber" "teal" "violet"] at ["\"scripts/example_paint.py\" \"=COLORS/tuple\" \"tuple\"" "\"scripts/example_theme.py\" \"=COLORS/tuple\" \"tuple\""]`},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			rule := invariantstest.Rule(t, vocabsets.Family, tc.rule)
			result := invariants.Evaluate(tc.seeded, rule)
			invariantstest.Expect(t, result, invariantstest.Violates, 1)
			invariantstest.ExpectSite(t, result.Violations, tc.file, tc.line, tc.key)
			invariantstest.Expect(t, invariants.Evaluate(shared, rule), invariantstest.Passes, 0)
		})
	}
}

// repositoryWith returns a corpus over the trees the vocabulary rules read,
// linked from the repository, with extra files added.
func repositoryWith(t *testing.T, source *invariants.Corpus, extra map[string]string) *invariants.Corpus {
	t.Helper()
	root := t.TempDir()
	for _, tree := range []string{
		"docs/openapi", "lycaon-den/src", "lycaon-den/shared", "lycaon/cmd", "lycaon/config", "lycaon/go.mod", "lycaon/go.sum",
		"lycaon/internal", "lycaon/pkg", "lycaon/test", "schemas", "scripts", "third_party/gotreesitter",
	} {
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
			if !entry.Type().IsRegular() {
				return nil
			}
			return linkOrCopy(file, to)
		}))
	}
	for rel, text := range extra {
		contractcheck.FailErr(t, "write "+rel, os.WriteFile(filepath.Join(root, filepath.FromSlash(rel)), []byte(text), 0o600))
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
