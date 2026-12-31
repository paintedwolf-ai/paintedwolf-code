package invariants_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/vendorpin"
)

// TestThirdPartyCopies changes one thing at a time in a small third_party folder.
func TestThirdPartyCopies(t *testing.T) {
	const (
		recorded = "third-party-copies-are-recorded"
		matches  = "third-party-copies-are-release-plus-patch"
		ledger   = "third_party/provenance.yaml"
		demoLine = 2
	)
	sum := func(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }
	release := sum(sum("MIT\n") + "  ./LICENSE\n" + sum("one\n") + "  ./sub/a.txt\n")
	base := map[string]string{
		ledger: "vendors:\n  - id: demo\n    upstream: https://example.org/demo\n    ref: v1\n    commit: " + strings.Repeat("a", 40) +
			"\n    tree_sha256: " + release + "\n    patches: [demo.patch]\n  - id: mlx\n    pins: pin.json\n",
		"third_party/demo/LICENSE":   "MIT\n",
		"third_party/demo/sub/a.txt": "two\n",
		"third_party/demo/ours.txt":  "ours\n",
		"third_party/demo.patch": "--- a/sub/a.txt\n+++ b/sub/a.txt\n@@ -1 +1 @@\n-one\n+two\n" +
			"--- /dev/null\n+++ b/ours.txt\n@@ -0,0 +1 @@\n+ours\n",
		"third_party/mlx/source.tar.gz": "archive",
		"third_party/mlx/source.patch":  "source change",
		"third_party/mlx/crate.patch":   "crate change",
		"third_party/mlx/pin.json": `{"sources": [{"archive": "source.tar.gz", "sha256": "` + sum("archive") +
			`", "patch": {"file": "source.patch", "sha256": "` + sum("source change") +
			`"}}], "mlx_sys_crate": {"patch": {"file": "crate.patch", "sha256": "` + sum("crate change") + `"}}}`,
	}
	for _, rule := range []string{recorded, matches} {
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, base), invariantstest.Rule(t, vendorpin.Family, rule)), invariantstest.Passes, 0)
	}

	beforeMLX, _, _ := strings.Cut(base[ledger], "  - id: mlx")
	mlxLine := 1 + strings.Count(beforeMLX, "\n")
	for _, tc := range []struct {
		name, rule, file string
		line             int
		key              string
		change           map[string]string
		remove           string
		executable       string
	}{
		{name: "changed file", rule: matches, file: ledger, line: demoLine, key: "demo", change: map[string]string{"third_party/demo/LICENSE": "BSD\n"}},
		{name: "added file", rule: matches, file: ledger, line: demoLine, key: "demo", change: map[string]string{"third_party/demo/new.txt": "new\n"}},
		{name: "removed file", rule: matches, file: ledger, line: demoLine, key: "demo", remove: "third_party/demo/LICENSE"},
		{name: "removed patched file", rule: matches, file: ledger, line: demoLine, key: "demo", remove: "third_party/demo/sub/a.txt"},
		{name: "changed patch", rule: matches, file: ledger, line: demoLine, key: "demo", change: map[string]string{
			"third_party/demo.patch": strings.Replace(base["third_party/demo.patch"], "-one", "-uno", 1),
		}},
		{name: "executable file", rule: matches, file: ledger, line: demoLine, key: "demo", executable: "third_party/demo/LICENSE"},
		{name: "changed archive", rule: matches, file: ledger, line: mlxLine, key: "mlx", change: map[string]string{"third_party/mlx/source.tar.gz": "other"}},
		{name: "changed crate patch", rule: matches, file: ledger, line: mlxLine, key: "mlx", change: map[string]string{"third_party/mlx/crate.patch": "other"}},
		{name: "unpinned file", rule: matches, file: ledger, line: mlxLine, key: "mlx", change: map[string]string{"third_party/mlx/extra.zip": "extra"}},
		{name: "folder without entry", rule: recorded, file: "third_party/other", key: "other", change: map[string]string{"third_party/other/a.txt": "a\n"}},
		{name: "patch without entry", rule: recorded, file: "third_party/other.patch", key: "other.patch", change: map[string]string{"third_party/other.patch": "a\n"}},
		{name: "entry without patch", rule: recorded, file: ledger, line: demoLine, key: "demo", remove: "third_party/demo.patch"},
		{name: "entry without commit", rule: recorded, file: ledger, line: demoLine, key: "demo", change: map[string]string{
			ledger: strings.Replace(base[ledger], strings.Repeat("a", 40), "main", 1),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := invariantstest.With(base, tc.change)
			delete(files, tc.remove)
			c := invariantstest.Fixture(t, files)
			if tc.executable != "" {
				testutil.FailErr(t, "make the file executable", os.Chmod(c.Path(tc.executable), 0o755))
			}
			res := invariants.Evaluate(c, invariantstest.Rule(t, vendorpin.Family, tc.rule))
			invariantstest.Expect(t, res, invariantstest.Violates, 1)
			invariantstest.ExpectSite(t, res.Violations, tc.file, tc.line, 0, invariants.ID{Call: "check", Finding: "violation", Key: tc.key})
		})
	}

	t.Run("entry without folder", func(t *testing.T) {
		files := invariantstest.With(base, nil)
		for name := range files {
			if strings.HasPrefix(name, "third_party/demo/") {
				delete(files, name)
			}
		}
		res := invariants.Evaluate(invariantstest.Fixture(t, files), invariantstest.Rule(t, vendorpin.Family, recorded))
		invariantstest.Expect(t, res, invariantstest.Violates, 1)
		invariantstest.ExpectSite(t, res.Violations, ledger, demoLine, 0, invariants.ID{Call: "check", Finding: "violation", Key: "demo"})
	})
}
