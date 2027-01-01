package commands

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/scan/testfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

const (
	joinsGo = "package shop\n\nimport \"example.org/lib\"\n\nfunc Total() { lib.Price() }\n\nfunc Checkout() { Total() }\n"
	joinsJS = "import { price } from '@shop/price';\nfunction total() { return price(); }\nfunction cart() { return total(); }\n"
)

var joinsSQL = regexp.MustCompile("(?s)```sql\n(.*?);\n```")

// joinsTaught returns the queries a skill's reference gives the model.
func joinsTaught(t *testing.T, r *secretSinkRun, skill, reference string, want int) []string {
	t.Helper()
	out := recordsTurn(t, r, wiring.CitableStep{Tool: "skills_read", Args: map[string]any{"need": skill, "resource": reference}})[0]
	var queries []string
	for _, m := range joinsSQL.FindAllStringSubmatch(out.Content, -1) {
		queries = append(queries, m[1])
	}
	if len(queries) != want {
		t.Fatalf("%s/%s teaches %d queries, want %d:\n%s", skill, reference, len(queries), want, out.Content)
	}
	return queries
}

// joinsWithout drops one condition from a taught query, which is the failing
// control for the invariant that condition holds.
func joinsWithout(t *testing.T, sql, condition string) string {
	t.Helper()
	if strings.Count(sql, condition) != 1 {
		t.Fatalf("%q is not in the taught query once:\n%s", condition, sql)
	}
	return strings.Replace(sql, condition, "", 1)
}

func joinsWrite(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		path := filepath.Join(dir, name)
		testutil.FailErr(t, "create "+name, os.MkdirAll(filepath.Dir(path), 0o750))
		testutil.FailErr(t, "write "+name, os.WriteFile(path, []byte(body), 0o600))
	}
}

// joinsRead runs one read in alpha, with beta attached as db1.
func joinsRead(t *testing.T, r *secretSinkRun, sql string, status int) []string {
	t.Helper()
	out := recordsTurn(t, r, wiring.CitableStep{Command: `sqlite3 -readonly "$db/alpha.db" "ATTACH '$db/beta.db' AS db1; ` + sql + `"`})[0]
	result, ok := probeOutcome(t, out)
	if !ok || result.Refusal != nil || result.Status != status {
		t.Fatalf("%s: want status %d, got %+v", sql, status, result)
	}
	if strings.TrimSpace(result.Stdout) == "" {
		return nil
	}
	return strings.Split(strings.TrimSpace(result.Stdout), "\n")
}

func joinsWant(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n got %q\nwant %q", what, got, want)
	}
}

func joinsIn(sql, database string) string { return strings.ReplaceAll(sql, "main.", database+".") }

// joinsLongHistory commits shop.go once and then another file count times.
func joinsLongHistory(t *testing.T, dir string, count int) {
	t.Helper()
	var in bytes.Buffer
	for i := range count + 1 {
		name, body := "n.txt", fmt.Sprint(i)
		if i == 0 {
			name, body = "shop.go", joinsGo
		}
		fmt.Fprintf(&in, "commit refs/heads/main\ncommitter F <f@example.com> %d +0000\ndata 1\nc\nM 100644 inline %s\ndata %d\n%s\n", 1700000000+i, name, len(body), body)
	}
	out, code, err := gitexec.Run(t.Context(), dir, []string{"fast-import", "--quiet"}, gitexec.Opts{Profile: gitexec.ProfileHermetic, Input: in.Bytes()})
	testutil.FailErr(t, "import history", err)
	if code != 0 {
		t.Fatalf("git fast-import exited %d: %s", code, out)
	}
}

// Commits meet today's definitions by path. A merge is not another change, and
// only a rename Git recorded joins two paths. Every query is the one the
// history guidance gives.
func TestChurnMeetsStructureByPath(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	helper := "package shop\n\nfunc Helper() string {\n\treturn \"a helper that keeps its text\"\n}\n"
	commit := func(message string, files map[string]string) {
		joinsWrite(t, run.dir, files)
		recordsGit(t, run.dir, "add", "-A")
		recordsGit(t, run.dir, "commit", "-m", message)
	}
	recordsGit(t, run.dir, "init")
	commit("first", map[string]string{"shop.go": joinsGo, "helper.go": helper, "copied.go": strings.ReplaceAll(helper, "Helper", "Copied"), "cart.js": joinsJS})
	commit("second", map[string]string{"shop.go": joinsGo + "\nfunc Refund() {}\n"})
	recordsGit(t, run.dir, "mv", "helper.go", "support.go")
	recordsGit(t, run.dir, "commit", "-m", "rename")
	renamed := recordsGit(t, run.dir, "rev-parse", "HEAD")
	recordsGit(t, run.dir, "rm", "-q", "copied.go")
	recordsGit(t, run.dir, "commit", "-m", "remove")
	commit("again", map[string]string{"copy.go": strings.ReplaceAll(helper, "Helper", "Copied")})
	recordsGit(t, run.dir, "checkout", "-b", "side")
	commit("side", map[string]string{"cart.js": joinsJS + "function pay() { cart(); }\n"})
	recordsGit(t, run.dir, "checkout", "main")
	recordsGit(t, run.dir, "merge", "--no-ff", "-m", "merge", "side")
	recordsGit(t, run.dir, "checkout", "--detach")

	beta := t.TempDir()
	joinsWrite(t, beta, map[string]string{"shop.go": joinsGo})
	joinsLabels(t, run.h, sess.ProjectID, run.h.AttachProjectRoot(t, sess.ProjectID, beta))
	taught := joinsTaught(t, run, "investigate-code-history", "references/churn-and-structure.md", 2)
	churn, renames := taught[0], taught[1]

	rows := func(cart int) []string {
		var js []string
		for _, f := range []string{"cart|1", "total|1", "pay|0"} {
			js = append(js, fmt.Sprintf("cart.js|%d|cart.%s", cart, f))
		}
		golang := []string{"shop.go|2|Total|1", "shop.go|2|Checkout|0", "shop.go|2|Refund|0"}
		rest := []string{"copy.go|1|Copied|0", "support.go|1|Helper|0"}
		if cart > 2 {
			return slices.Concat(js, golang, rest)
		}
		return slices.Concat([]string{js[0], js[1], golang[0], js[2]}, golang[1:], rest)
	}
	joinsWant(t, "churn on a detached HEAD", joinsRead(t, run, churn, 3), rows(2)...)
	joinsWant(t, "control: merges counted as changes",
		joinsRead(t, run, joinsWithout(t, churn, "\n  WHERE sha NOT IN (SELECT sha FROM main.git_commits WHERE parent_count > 1)"), 3), rows(3)...)
	joinsWant(t, "churn in a root with no repository", joinsRead(t, run, joinsIn(churn, "db1"), 3))
	joinsWant(t, "recorded renames", joinsRead(t, run, renames, 0), renamed+"|helper.go|support.go")

	// A history past the work limit ends in the typed stop, and naming the file
	// brings the same query back within it.
	recordsGit(t, beta, "init")
	joinsLongHistory(t, beta, gitrelations.DefaultMaxCommitFilesWork+1)
	stopped := recordsTurn(t, run, wiring.CitableStep{Command: `sqlite3 -readonly "$db/beta.db" "` + churn + `"`})[0]
	if result, ok := probeOutcome(t, stopped); !ok || result.Refusal == nil || result.Refusal.Code != policycode.CommandDatabaseStopped.String() || result.Stdout != "" {
		t.Errorf("history past the limit = %+v", result)
	}
	named := strings.Replace(joinsIn(churn, "db1"), "parent_count > 1)", "parent_count > 1) AND path = 'shop.go'", 1)
	joinsWant(t, "churn of one named file", joinsRead(t, run, named, 3), "shop.go|1|Total|1", "shop.go|1|Checkout|0")

	shown := recordsTurn(t, run, wiring.CitableStep{Command: "git show " + renamed + "^:./helper.go"}, wiring.CitableStep{Command: "git show " + renamed + ":./support.go"})
	for _, out := range shown {
		if result, ok := probeOutcome(t, out); !ok || result.Stdout != helper {
			t.Errorf("the renamed file's version = %+v, want %q", result, helper)
		}
	}
}

// dependenciesFinding is a finding as the dependency scanner gives it: a
// package in a file, without a line.
func dependenciesFinding(id, path, system, name, version string) wire.SecurityFinding {
	return scanfindings.BuildSecurityFinding(scanfindings.FindingBuildOpts{
		DriverID: "osv", ToolName: "osv", RuleID: id, Level: wire.FindingLevelHigh, Message: "vulnerable " + name, Kind: wire.FindingKindSCA,
		Locations: []wire.SecurityFindingLocation{{URI: path}},
		Advisory:  testfixture.AdvisoryWithPackage(id, name, version, system),
	})
}

// dependenciesCaller requires a Go module whose package is not named like its
// path, a second one with a written name, and an npm package that brings in
// another.
var dependenciesCaller = map[string]string{
	"go.mod": "module example.org/shop\n\ngo 1.25.0\n\nrequire (\n\texample.org/cards/v3 v3.0.1\n\texample.org/lib v1.2.3\n)\n",
	"shop.go": `package shop

import (
	"example.org/cards/v3"
	price "example.org/lib"
)

func Total() { price.Sum(); deck.Deal() }

func Checkout() { Total() }

type rate struct{}

func (rate) Sum() {}

func Local(price rate) { price.Sum() }
`,
	"web/package.json":      `{"name": "web", "version": "1.0.0", "dependencies": {"@shop/price": "^1.0.0"}}`,
	"web/package-lock.json": `{"lockfileVersion": 3, "packages": {"": {"dependencies": {"@shop/price": "^1.0.0"}}, "node_modules/@shop/price": {"version": "1.4.0", "dependencies": {"deep": "^2.0.0"}}, "node_modules/deep": {"version": "2.0.0"}}}`,
	"web/cart.js":           "import { sum } from '@shop/price';\n\nfunction total() { return sum(); }\n",
	"web/other.js":          "import { sum } from 'elsewhere';\n\nfunction other() { return sum(); }\n",
}

// A finding leads to the code that uses its package or the requirement that
// brings it in, in its own root and only while its file has the scanned bytes.
func TestDependencyFindingsReachTheCodeThatUsesThem(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	joinsWrite(t, run.dir, dependenciesCaller)
	joinsWrite(t, run.dir, map[string]string{
		"alias/package.json": `{"dependencies":{"short":"npm:long@1.0.0"}}`,
		"alias/package-lock.json": `{"lockfileVersion":3,"packages":{
 "":{"dependencies":{"short":"npm:long@1.0.0"}},
 "node_modules/short":{"name":"long","version":"1.0.0","dependencies":{"leaf":"1.0.0"}},
 "node_modules/leaf":{"version":"1.0.0"}}}`,
		"alias/use.js":    "import { call } from 'short';\nfunction run() { call(); }\n",
		"pn/package.json": `{"dependencies":{"other":"npm:long@1.0.0"}}`,
		"pn/pnpm-lock.yaml": `lockfileVersion: '9.0'
importers:
  .:
    dependencies:
      other: { version: long@1.0.0 }
snapshots:
  long@1.0.0:
    dependencies: { leaf: 1.0.0 }
  leaf@1.0.0: {}`,
		"pn/use.js": "import { call } from 'other';\nfunction run() { call(); }\n",
	})
	beta := t.TempDir()
	joinsWrite(t, beta, map[string]string{"go.mod": dependenciesCaller["go.mod"], "beta.go": "package shop\n\nimport price \"example.org/lib\"\n\nfunc Beta() { price.Sum() }\n"})
	joinsLabels(t, run.h, sess.ProjectID, run.h.AttachProjectRoot(t, sess.ProjectID, beta))
	alphaDir, err := scan.CanonicalPath(run.dir)
	testutil.FailErr(t, "canonical folder", err)
	pass := startScanPass(t, run.h, sess.ProjectID)
	var scanID string
	for range 2 {
		alpha := false
		settled := run.h.SettleNextScan(t, pass, func(dir string) []wire.SecurityFinding {
			if alpha = dir == alphaDir; !alpha {
				return nil
			}
			return []wire.SecurityFinding{
				dependenciesFinding("ALIAS-NPM", "alias/package-lock.json", "npm", "long", "1.0.0"),
				dependenciesFinding("ALIAS-NPM-LEAF", "alias/package-lock.json", "npm", "leaf", "1.0.0"),
				dependenciesFinding("ALIAS-PN", "pn/pnpm-lock.yaml", "npm", "long", "1.0.0"),
				dependenciesFinding("ALIAS-PN-LEAF", "pn/pnpm-lock.yaml", "npm", "leaf", "1.0.0"),
				dependenciesFinding("OSV-CARDS", "go.mod", "go", "example.org/cards/v3", "3.0.1"),
				dependenciesFinding("OSV-DEEP", "web/package-lock.json", "npm", "deep", "2.0.0"),
				dependenciesFinding("OSV-LIB", "go.mod", "go", "example.org/lib", "1.2.3"),
			}
		})
		if alpha {
			scanID = settled.ID
		}
	}
	taught := joinsTaught(t, run, "triage-security-findings", "references/dependency-reach.md", 2)
	reach := strings.ReplaceAll(taught[0], "<scan_id>", scanID)
	steps := strings.ReplaceAll(taught[1], "<scan_id>", scanID)

	const (
		aliasNPM = "ALIAS-NPM|long|1.0.0|alias/package-lock.json|alias/package.json|short|alias/use.js|1|short|2|call||alias.use.run|"
		leafNPM  = "ALIAS-NPM-LEAF|leaf|1.0.0|alias/package-lock.json|alias/package.json|short|alias/use.js|1|short|2|call||alias.use.run|"
		aliasPN  = "ALIAS-PN|long|1.0.0|pn/pnpm-lock.yaml|pn/package.json|other|pn/use.js|1|other|2|call||pn.use.run|"
		leafPN   = "ALIAS-PN-LEAF|leaf|1.0.0|pn/pnpm-lock.yaml|pn/package.json|other|pn/use.js|1|other|2|call||pn.use.run|"
		cards    = "OSV-CARDS|example.org/cards/v3|3.0.1|go.mod|go.mod|example.org/cards/v3|shop.go|4|example.org/cards/v3|8|deck.Deal|deck|Total|Checkout"
		deep     = "OSV-DEEP|deep|2.0.0|web/package-lock.json|web/package.json|@shop/price|web/cart.js|1|@shop/price|3|sum||web.cart.total|"
		lib      = "OSV-LIB|example.org/lib|1.2.3|go.mod|go.mod|example.org/lib|shop.go|5|example.org/lib|8|price.Sum||Total|Checkout"
	)
	joinsWant(t, "reach", joinsRead(t, run, reach, 3), aliasNPM, leafNPM, aliasPN, leafPN, cards, deep, lib)
	joinsWant(t, "control: joined to the packages of another root",
		joinsRead(t, run, strings.NewReplacer("main.packages", "db1.packages", "main.imports", "db1.imports", "main.unresolved_calls", "db1.unresolved_calls", "main.definitions", "db1.definitions", "main.calls", "db1.calls").Replace(reach), 3),
		"OSV-LIB|example.org/lib|1.2.3|go.mod|go.mod|example.org/lib|beta.go|3|example.org/lib|5|price.Sum||Beta|")
	joinsWant(t, "control: without the requirement that brings a package in",
		joinsRead(t, run, strings.Replace(reach, "coalesce(q.requirement, f.package_name)", "f.package_name", 1), 3), cards, lib)

	// The manifest now requires a fixed version. The lock file is unchanged.
	joinsWrite(t, run.dir, map[string]string{"go.mod": strings.Replace(dependenciesCaller["go.mod"], "v1.2.3", "v1.2.4", 1)})
	joinsWant(t, "reach after the manifest changed", joinsRead(t, run, reach, 3), aliasNPM, leafNPM, aliasPN, leafPN, deep)
	joinsWant(t, "control: findings of other bytes", joinsRead(t, run, joinsWithout(t, reach, " AND f.artifact_current = 1"), 3), aliasNPM, leafNPM, aliasPN, leafPN, cards, deep, lib)
	joinsWant(t, "where the way ended", joinsRead(t, run, steps+" ORDER BY 1", 0),
		"ALIAS-NPM|alias/package-lock.json|long|1|short", "ALIAS-NPM-LEAF|alias/package-lock.json|leaf|1|short",
		"ALIAS-PN|pn/pnpm-lock.yaml|long|1|other", "ALIAS-PN-LEAF|pn/pnpm-lock.yaml|leaf|1|other",
		"OSV-CARDS|go.mod|example.org/cards/v3|0|", "OSV-DEEP|web/package-lock.json|deep|1|@shop/price", "OSV-LIB|go.mod|example.org/lib|0|")
}

// A call in one project meets the export of another only through the package
// that the caller requires and the other declares.
func TestCallsReachTheExportsOfAnotherProject(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	joinsWrite(t, run.dir, dependenciesCaller)
	beta := t.TempDir()
	joinsWrite(t, beta, map[string]string{
		"cards/go.mod": "module example.org/cards/v3\n\ngo 1.25.0\n", "cards/deck.go": "package deck\n\nfunc Deal() {}\n",
		// Same members in packages that the caller does not require.
		"near/go.mod": "module example.org/near\n\ngo 1.25.0\n", "near/deck.go": "package deck\n\nfunc Deal() {}\n\nfunc Sum() {}\n",
		"price/package.json": `{"name": "@shop/price", "version": "1.5.0", "type": "module", "exports": "./index.js"}`,
		"price/index.js":     "export function sum() { return 1; }\n",
		"tally/package.json": `{"name": "tally", "version": "1.5.0", "type": "module", "exports": "./index.js"}`,
		"tally/index.js":     "export function sum() { return 2; }\n",
	})
	joinsLabels(t, run.h, sess.ProjectID, run.h.AttachProjectRoot(t, sess.ProjectID, beta))
	link := strings.ReplaceAll(joinsTaught(t, run, "upgrade-dependencies", "references/links_between_projects.md", 1)[0], "peer.", "db1.") + " ORDER BY 1, 2, 7, 8"

	const (
		deal = "shop.go|8|v3.0.1|||Deal|cards/deck.go|3"
		sum  = "web/cart.js|3|^1.0.0||1.5.0|sum|price/index.js|1"
	)
	joinsWant(t, "links", joinsRead(t, run, link, 3), deal, sum)
	joinsWant(t, "control: any package with that name in its clause",
		joinsRead(t, run, joinsWithout(t, joinsWithout(t, joinsWithout(t, link, " AND p.name = r.name"), " AND e.module = i.module"), " AND p.ecosystem = r.ecosystem"), 3),
		deal, "shop.go|8|v3.0.1|||Deal|near/deck.go|3", "shop.go|8|v1.2.3|||Sum|near/deck.go|5", sum, "web/cart.js|3|^1.0.0||1.5.0|sum|tally/index.js|1")

	// The exporter's package clause decides, not the module's path.
	testutil.FailErr(t, "rename the package", os.WriteFile(filepath.Join(beta, "cards/deck.go"), []byte("package cards\n\nfunc Deal() {}\n"), 0o600))
	joinsWant(t, "links after the exporter's package took another name", joinsRead(t, run, link, 3), sum)
}
