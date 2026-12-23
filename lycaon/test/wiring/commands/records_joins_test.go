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

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

const (
	joinsModule = "module example.org/shop\ngo 1.25.0\nrequire example.org/lib v1.2.3\nrequire example.org/other v1.0.0\n"
	joinsGo     = "package shop\n\nimport \"example.org/lib\"\n\nfunc Total() { lib.Price() }\n\nfunc Checkout() { Total() }\n"
	// joinsLocal calls a parameter that has the package's name.
	joinsLocal = "\nfunc Refund() {}\n\ntype rate struct{}\n\nfunc (rate) Price() {}\n\nfunc Local(lib rate) { lib.Price() }\n"
	joinsPair  = "package shop\n\nimport (\"example.org/lib\"; \"example.org/other\")\n\nfunc Pair() { other.Run() }\n"
	joinsNPM   = "{\"name\":\"@shop/cart\",\"type\":\"module\",\"version\":\"1.0.0\",\n\"dependencies\":{\"@shop/price\":\"1.2.3\"}}"
	joinsJS    = "import { price } from '@shop/price';\nfunction total() { return price(); }\nfunction cart() { return total(); }\n"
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

// A finding reaches code only through the package its scanned manifest named,
// in its own root, while that manifest is current. Every query is the one the
// triage guidance gives.
func TestDependencyFindingReachesOnlyItsCurrentPackage(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	joinsWrite(t, run.dir, map[string]string{
		"go.mod": joinsModule, "shop.go": joinsGo + joinsLocal, "pair.go": joinsPair,
		"requirements.txt": "requests==2.0.0\n", "app.py": "import requests\n\ndef get():\n    return requests.get('x')\n",
		"Cargo.toml": "[dependencies]\nserde = \"1.0.0\"\n", "main.rs": "use serde::to;\nfn run() { to(); }\n",
	})
	// The same Go manifest at the same path, and an npm package.
	beta := t.TempDir()
	joinsWrite(t, beta, map[string]string{"go.mod": joinsModule, "shop.go": joinsGo, "package.json": joinsNPM, "cart.js": joinsJS})
	betaID := run.h.AttachProjectRoot(t, sess.ProjectID, beta)
	joinsLabels(t, run.h, sess.ProjectID, betaID)
	alphaDir, err := scan.CanonicalPath(run.dir)
	testutil.FailErr(t, "canonical folder", err)
	finding := func(rule, path string, line int) wire.SecurityFinding {
		return findingstest.Finding(rule, wire.FindingLevelHigh, "vulnerable "+rule, path, line)
	}
	pass := startScanPass(t, run.h, sess.ProjectID)
	for range 2 {
		run.h.SettleNextScan(t, pass, func(dir string) []wire.SecurityFinding {
			if dir != alphaDir {
				return []wire.SecurityFinding{finding("npm-price", "package.json", 2)}
			}
			return []wire.SecurityFinding{
				finding("go-none", "go.mod", 2), finding("go-lib", "go.mod", 3), finding("go-other", "go.mod", 4),
				finding("pip-requests", "requirements.txt", 1), finding("cargo-serde", "Cargo.toml", 2),
			}
		})
	}
	taught := joinsTaught(t, run, "triage-security-findings", "references/dependency-reach.md", 2)
	reach, historical := taught[0], taught[1]

	lib := "go-lib|example.org/lib|v1.2.3|shop.go|5|lib.Price|Total|Checkout"
	other := "go-other|example.org/other|v1.0.0|pair.go|5|other.Run|Pair|"
	joinsWant(t, "current reach in Go", joinsRead(t, run, reach, 3), lib, other)
	joinsWant(t, "current reach in npm", joinsRead(t, run, joinsIn(reach, "db1"), 3), "npm-price|@shop/price|1.2.3|cart.js|2|price|cart.total|cart.cart")
	joinsWant(t, "nothing is historical yet", joinsRead(t, run, historical, 3))
	joinsWant(t, "languages with full package evidence", joinsRead(t, run, "SELECT lang FROM capabilities WHERE relation = 'package_evidence' AND support = 'complete'", 0))

	// Only the findings are read whole; every other relation is looked up.
	plan := joinsRead(t, run, "EXPLAIN QUERY PLAN "+reach, 0)
	if whole := slices.DeleteFunc(slices.Clone(plan), func(step string) bool { return !strings.Contains(step, "VIRTUAL TABLE INDEX 0:") }); len(whole) != 1 || !strings.Contains(whole[0], "SCAN f ") {
		t.Errorf("the reach query scans %q", whole)
	}

	joinsWant(t, "control: the call may go to a local name",
		joinsRead(t, run, joinsWithout(t, reach, "\n  AND u.reason NOT IN ('dynamic_receiver', 'shadowed_binding', 'lexical_binding')"), 3),
		lib, "go-lib|example.org/lib|v1.2.3|shop.go|15|lib.Price|Local|", other)
	joinsWant(t, "control: another import on the line",
		joinsRead(t, run, joinsWithout(t, reach, " AND i.module = replace(p.package_name, '/', '.')"), 3),
		"go-lib|example.org/lib|v1.2.3|pair.go|5|other.Run|Pair|", lib, other)
	joinsWant(t, "control: a finding of one root against the code of the other",
		joinsRead(t, run, strings.Replace(joinsIn(reach, "db1"), "db1.scan_findings", "main.scan_findings", 1), 3), lib)

	// The delivered finding is one the model can cite.
	joinsRead(t, run, "SELECT scan_id, fingerprint, rule_id, summary FROM scan_findings WHERE rule_id = 'go-lib'", 0)
	ledger, err := run.h.Store.Evidence.LoadLedger(t.Context(), run.session)
	testutil.FailErr(t, "load evidence", err)
	if verdict := evidence.ResolveObservation(evidence.CitationRoots{ProjectDir: run.dir}, ledger, "scan#1", evidence.Triple{}); verdict.Verdict != evidence.VerdictTraced {
		t.Errorf("scan#1 verdict = %+v", verdict)
	}

	// Another requirement takes the scanned line, without a commit.
	joinsWrite(t, run.dir, map[string]string{
		"go.mod":  strings.Replace(joinsModule, "require", "require example.org/extra v0.1.0\nrequire", 1),
		"tool.go": "package shop\n\nimport \"example.org/extra\"\n\nfunc Tool() { extra.Run() }\n",
	})
	joinsWant(t, "reach after the manifest changed", joinsRead(t, run, reach, 3))
	joinsWant(t, "control: joined by path and line alone",
		joinsRead(t, run, joinsWithout(t, reach, " AND p.manifest_digest = f.artifact_digest"), 3),
		"go-lib|example.org/extra|v0.1.0|tool.go|5|extra.Run|Tool|", strings.Replace(lib, "go-lib", "go-other", 1))
	var names []string
	for _, f := range []struct {
		rule string
		line int
	}{{"go-lib", 3}, {"go-none", 2}, {"go-other", 4}} {
		for i, now := range []string{"extra|v0.1.0", "lib|v1.2.3", "other|v1.0.0"} {
			names = append(names, fmt.Sprintf("historical|%s|vulnerable %s|go.mod|%d|example.org/%s|%d", f.rule, f.rule, f.line, now, i+3))
		}
	}
	joinsWant(t, "historical correlation", joinsRead(t, run, historical, 3), names...)
}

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
