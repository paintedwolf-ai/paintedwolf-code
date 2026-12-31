package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

var persistenceSharedDirsTree = map[string]string{
	"lycaon/internal/blobstore/blobstore.go": "package blobstore\n\nimport \"os\"\n\ntype Store struct{}\n\n" +
		"func (Store) Put() {}\nfunc (Store) Maintain() {}\n" +
		"func (Store) removeBlob(dir string) { _ = os.RemoveAll(dir) }\n" +
		"func (Store) releaseStage(path string) { _ = os.Remove(path) }\n" +
		"func (Store) hasRetentions(p string) { _, _ = os.ReadDir(p); _ = os.Remove(p) }\n" +
		"func (Store) releaseRetentionMarker(p string) { _, _ = os.ReadDir(p); _ = os.Remove(p) }\n",
	"lycaon/internal/contentblob/contentblob.go": "package contentblob\n",
	"lycaon/internal/blobcache/cas.go":           "package blobcache\n",
	"lycaon/internal/bloblifecycle/remove.go":    "package bloblifecycle\n\nfunc RemoveTree(string) error { return nil }\n",
}

func TestSharedDirectoryRemoval(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "persistence-no-shared-dir-removal-outside-pruners")

	const file = "lycaon/internal/blobstore/blobstore.go"
	seed := func(code string) map[string]string {
		return invariantstest.With(persistenceSharedDirsTree, map[string]string{
			file: strings.Replace(persistenceSharedDirsTree[file], "_ = os.Remove(path)", code, 1),
		})
	}

	for name, tc := range map[string]struct {
		rule  invariants.Invariant
		files map[string]string
		want  invariantstest.Outcome
	}{
		"clean": {
			rule:  rule,
			files: persistenceSharedDirsTree,
			want:  invariantstest.Passes,
		},
		"seeded violation releaseStage removes listed dir": {
			rule:  rule,
			files: seed("_, _ = os.ReadDir(path); _ = os.Remove(path)"),
			want:  invariantstest.Violates,
		},
		"seeded violation releaseStage removes parent dir": {
			rule: rule,
			files: invariantstest.With(persistenceSharedDirsTree, map[string]string{
				"lycaon/internal/blobstore/parent.go": "package blobstore\nimport (\"os\"; \"path/filepath\")\nfunc releaseStage(path string) { _ = os.Remove(filepath.Dir(path)) }\n",
			}),
			want: invariantstest.Violates,
		},
		"seeded violation non-pruner RemoveAll": {
			rule: rule,
			files: invariantstest.With(persistenceSharedDirsTree, map[string]string{
				"lycaon/internal/contentblob/wipe.go": "package contentblob\n\nimport \"os\"\n\nfunc wipe(d string) { _ = os.RemoveAll(d) }\n",
			}),
			want: invariantstest.Violates,
		},
		"seeded value use of os.Remove": {
			rule:  rule,
			files: seed("_ = os.Remove"),
			want:  invariantstest.Violates,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := invariants.Evaluate(invariantstest.Fixture(t, tc.files), tc.rule)
			invariantstest.Expect(t, res, tc.want, 1)
			if name == "seeded value use of os.Remove" {
				invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/blobstore/blobstore.go", 10, 49, invariants.ID{Call: "calls_to", Finding: "value_use", Key: "internal/blobstore/blobstore.go:Store.releaseStage"})
			} else if name == "seeded violation releaseStage removes listed dir" {
				invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/blobstore/blobstore.go", 10, 71, invariants.ID{Call: "check", Finding: "violation", Key: "internal/blobstore/blobstore.go:Store.releaseStage"})
			}
		})
	}
}

func TestDirectoryRoleFollowsTheOperand(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]argumentCase{
		"local alias": {
			"persistence-no-shared-dir-removal-outside-pruners", "internal/blobstore/paths.go",
			`package blobstore
import ("os"; "path/filepath")
func probe(path string) {
 parent := filepath.$(path)
 alias := parent
 _ = os.Remove(alias)
}
`, "Dir", "Base", 6, persistenceSharedDirsTree,
		},
		"caller": {
			"persistence-no-shared-dir-removal-outside-pruners", "internal/blobstore/paths.go",
			`package blobstore
import ("os"; "path/filepath")
func visit(path string) { probe(filepath.$(path)) }
func probe(dir string) { _ = os.Remove(dir) }
`, "Dir", "Base", 4, persistenceSharedDirsTree,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rule := invariantstest.Rule(t, forbiddencalls.Family, tc.rule)
			tc.checkRule(t, rule, tc.file+":probe")
		})
	}
}

func TestProjectTreeRemovalBoundaries(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "project-tree-removal-uses-verified-plan")
	files := map[string]string{
		"lycaon/internal/fseffect/tree.go": `package fseffect
type TreeRemoval struct{}
func (TreeRemoval) Remove() {}
func RemoveTreeGuarded() {}
`,
		"lycaon/internal/bloblifecycle/tree.go": `package bloblifecycle
func RemoveTree() {}
`,
		"lycaon/internal/project/host_data.go": `package project
import "github.com/lycaon/lycaon/internal/bloblifecycle"
func RemoveDraftScratch() { bloblifecycle.RemoveTree() }
func ReconcileHostStorage() { bloblifecycle.RemoveTree() }
`,
		"lycaon/internal/project/promotion_removal.go": `package project
import "github.com/lycaon/lycaon/internal/fseffect"
type PromotionEngine struct{}
func (*PromotionEngine) remove(plan fseffect.TreeRemoval) { plan.Remove() }
`,
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Passes, 1)
	for name, code := range map[string]string{
		"unconditional": `import "os"
func wipe(p string) { _ = os.RemoveAll(p) }`,
		"rooted": `import "os"
func wipe(root *os.Root, p string) { _ = root.RemoveAll(p) }`,
		"method value": `import fs "github.com/lycaon/lycaon/internal/fseffect"
func wipe() { _ = fs.TreeRemoval{}.Remove }`,
		"identity alone": `import fs "github.com/lycaon/lycaon/internal/fseffect"
func wipe() { fs.RemoveTreeGuarded() }`,
		"storage teardown": `import b "github.com/lycaon/lycaon/internal/bloblifecycle"
func wipe() { b.RemoveTree() }`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			seed := invariantstest.With(files, map[string]string{
				"lycaon/internal/project/wipe.go": "package project\n" + code,
			})
			res := invariants.Evaluate(invariantstest.Fixture(t, seed), rule)
			invariantstest.Expect(t, res, invariantstest.Violates, 1)
			invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/project/wipe.go", 3, res.Violations[0].Column, invariants.ID{Call: "check", Finding: "violation", Key: "internal/project/wipe.go:wipe"})
		})
	}
}
