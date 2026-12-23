package commands

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	scanmock "github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

const (
	joinsModule = "module example.org/shop\ngo 1.25.0\nrequire example.org/lib v1.2.3\n"
	joinsGo     = "package shop\n\nimport \"example.org/lib\"\n\nfunc Total() { lib.Price() }\n\nfunc Checkout() { Total() }\n"
	joinsNPM    = "{\"name\":\"@shop/cart\",\"type\":\"module\",\"version\":\"1.0.0\",\n\"dependencies\":{\"@shop/price\":\"1.2.3\"}}"
	joinsJS     = "import { price } from '@shop/price';\nexport function total() { return price(); }\n"

	// joinsCurrent attributes a finding only to the package its scanned
	// manifest named, while that manifest is still the current one.
	joinsCurrent = " p.manifest_path = f.path AND p.manifest_line = f.line AND p.manifest_digest = f.artifact_digest"
	// joinsByLine is the failing control: the identity of the bytes is dropped.
	joinsByLine = " p.manifest_path = f.path AND p.manifest_line = f.line"
)

func joinsReach(on string) string {
	return "SELECT f.rule_id, p.package_name, d.name, c.caller FROM scan_findings f JOIN package_evidence p ON" + on +
		" JOIN definitions d ON d.path = p.path AND d.kind = 'function' LEFT JOIN calls c ON c.callee_id = d.id ORDER BY 1, 2, 3, 4"
}

func joinsWrite(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		path := filepath.Join(dir, name)
		testutil.FailErr(t, "create "+name, os.MkdirAll(filepath.Dir(path), 0o750))
		testutil.FailErr(t, "write "+name, os.WriteFile(path, []byte(body), 0o600))
	}
}

// joinsScan completes one scan of dir as its files are now.
func joinsScan(t *testing.T, h *wiring.Harness, dir string, findings ...wire.SecurityFinding) {
	t.Helper()
	store := scan.NewSQLStore(h.DB)
	coordinator := scantest.Coordinator(t, store, nil)
	scanner := &scanmock.MockScanner{}
	coordinator.Registry = &scanmock.MockRegistry{Scanner: scanner}
	snapshot, _, err := coordinator.PublishSourceGeneration(t.Context(), dir)
	testutil.FailErr(t, "publish scanned source", err)
	_, err = coordinator.Enqueue(t.Context(), scan.EnqueueRequest{
		ProjectDir: dir, Categories: []wire.ScanCategory{wire.ScanCategorySecurity}, ScannerID: scanner.ID(),
		SourceSnapshotID: snapshot.ID, Trigger: wire.ScanTriggerManual,
	})
	testutil.FailErr(t, "enqueue scan", err)
	claimed, err := store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim scan", err)
	won, err := store.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{FindingsCount: len(findings), Findings: findings})
	testutil.FailErr(t, "complete scan", err)
	if !won {
		t.Fatal("another worker completed the scan")
	}
}

// joinsRows runs one read in alpha, with beta attached as db1.
func joinsRows(t *testing.T, r *secretSinkRun, sql string) []string {
	t.Helper()
	out := recordsTurn(t, r, wiring.CitableStep{Command: `sqlite3 -readonly "$db/alpha.db" "ATTACH '$db/beta.db' AS db1; ` + sql + `"`})[0]
	result, ok := probeOutcome(t, out)
	if !ok || result.Refusal != nil {
		t.Fatalf("%s: %+v", sql, result)
	}
	return strings.Fields(strings.TrimSpace(result.Stdout))
}

func joinsWant(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s = %q, want %q", what, got, want)
	}
}

// The joins the triage and churn guidance teaches answer from the version each
// row was read from. A finding reaches a package only through the bytes it was
// scanned in, one root's finding never reaches another root's package, and a
// commit's path is compared with today's definitions only by name.
func TestApplicationJoinsKeepVersionsAndRootsApart(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	joinsWrite(t, run.dir, map[string]string{"go.mod": joinsModule, "shop.go": joinsGo, "web/package.json": joinsNPM, "web/cart.js": joinsJS})
	recordsGit(t, run.dir, "init")
	recordsGit(t, run.dir, "add", ".")
	recordsGit(t, run.dir, "commit", "-m", "first")
	joinsWrite(t, run.dir, map[string]string{"shop.go": joinsGo + "\nfunc Refund() {}\n"})
	recordsGit(t, run.dir, "commit", "-am", "second")
	recordsGit(t, run.dir, "checkout", "--detach")

	// The same manifest at the same path, outside any repository.
	beta := t.TempDir()
	joinsWrite(t, beta, map[string]string{"go.mod": joinsModule, "shop.go": joinsGo})
	betaID := run.h.AttachProjectRoot(t, sess.ProjectID, beta)
	for label, where := range map[string]string{"alpha": "is_primary = 1", "beta": "id = '" + betaID + "'"} {
		_, err := run.h.DB.ExecContext(t.Context(), "UPDATE project_roots SET label = ? WHERE project_id = ? AND "+where, label, sess.ProjectID)
		testutil.FailErr(t, "label "+label, err)
	}
	joinsScan(t, run.h, run.dir,
		findingstest.Finding("dep-go", wire.FindingLevelHigh, "vulnerable library", "go.mod", 3),
		findingstest.Finding("dep-none", wire.FindingLevelHigh, "unused library", "go.mod", 2),
	)

	reach := []string{"dep-go|example.org/lib|Checkout|", "dep-go|example.org/lib|Refund|", "dep-go|example.org/lib|Total|Checkout"}
	joinsWant(t, "reach of a current finding", joinsRows(t, run, joinsReach(joinsCurrent)), reach...)

	// The delivered finding is one the model can cite.
	joinsRows(t, run, "SELECT scan_id, fingerprint, rule_id, summary FROM scan_findings WHERE rule_id = 'dep-go'")
	ledger, err := run.h.Store.Evidence.LoadLedger(t.Context(), run.session)
	testutil.FailErr(t, "load evidence", err)
	if verdict := evidence.ResolveObservation(evidence.CitationRoots{ProjectDir: run.dir}, ledger, "scan#1", evidence.Triple{}); verdict.Verdict != evidence.VerdictTraced {
		t.Errorf("scan#1 verdict = %+v", verdict)
	}

	foreign := "SELECT count(*) FROM db1.scan_findings; SELECT count(*) FROM scan_findings f JOIN db1.package_evidence p ON" + joinsCurrent
	joinsWant(t, "findings of the other root, then the join across roots", joinsRows(t, run, foreign), "0", "1")

	churn := "SELECT g.path, count(DISTINCT g.sha), count(DISTINCT d.id) FROM git_commit_files g LEFT JOIN definitions d ON d.path = g.path WHERE g.path LIKE '%.go' GROUP BY g.path"
	joinsWant(t, "churn against structure on a detached HEAD", joinsRows(t, run, churn), "shop.go|2|3")
	joinsWant(t, "churn in a root with no repository", joinsRows(t, run, "SELECT count(*) FROM db1.git_commit_files"), "0")

	// Another requirement takes the scanned line.
	joinsWrite(t, run.dir, map[string]string{
		"go.mod":  strings.Replace(joinsModule, "require", "require example.org/other v1.0.0\nrequire", 1),
		"tool.go": "package shop\n\nimport \"example.org/other\"\n\nfunc Tool() { other.Run() }\n",
	})
	joinsWant(t, "reach after the manifest changed", joinsRows(t, run, joinsReach(joinsCurrent)))
	joinsWant(t, "control: joined by path and line alone", joinsRows(t, run, joinsReach(joinsByLine)), "dep-go|example.org/other|Tool|")
}
