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
	"github.com/lycaon/lycaon/internal/testutil"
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
