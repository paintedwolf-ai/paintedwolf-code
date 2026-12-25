package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	workflowcomposition "github.com/lycaon/lycaon/internal/workflow/composition"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func recordsGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, code, err := gitexec.Run(t.Context(), dir, args, gitexec.Opts{
		Profile:     gitexec.ProfileHermetic,
		Identity:    &gitexec.Identity{Name: "Fixture Author", Email: "fixture@example.com", Timestamp: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)},
		ExtraConfig: []string{"init.defaultBranch=main", "protocol.file.allow=always"},
	})
	testutil.FailErr(t, "git "+strings.Join(args, " "), err)
	if code != 0 {
		t.Fatalf("git %s exited %d: %s", strings.Join(args, " "), code, out)
	}
	return strings.TrimSpace(string(out))
}

// recordsHistory commits each subject and returns "sha|subject", oldest first.
func recordsHistory(t *testing.T, dir string, subjects ...string) []string {
	t.Helper()
	testutil.FailErr(t, "create repository folder", os.MkdirAll(dir, 0o750))
	recordsGit(t, dir, "init")
	var rows []string
	for i, subject := range subjects {
		testutil.FailErr(t, "write tracked file", os.WriteFile(filepath.Join(dir, "tracked.txt"), fmt.Appendf(nil, "%s %d\n", subject, i), 0o600))
		recordsGit(t, dir, "add", "tracked.txt")
		recordsGit(t, dir, "commit", "-m", subject)
		rows = append(rows, recordsGit(t, dir, "rev-parse", "HEAD")+"|"+subject)
	}
	return rows
}

// recordsRoots is one session over a complete root and a shallow root, with a
// third repository attached only to another project.
type recordsRoots struct {
	run         *secretSinkRun
	alpha, beta []string
}

func newRecordsRoots(t *testing.T) *recordsRoots {
	t.Helper()
	run, sess := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	r := &recordsRoots{run: run, alpha: recordsHistory(t, run.dir, "alpha one", "alpha two")}

	origin := filepath.Join(t.TempDir(), "origin")
	full := recordsHistory(t, origin, "beta one", "beta two", "beta three")
	parent := t.TempDir()
	recordsGit(t, parent, "clone", "--depth", "1", "file://"+origin, "shallow")
	r.beta = full[2:]
	betaID := run.h.AttachProjectRoot(t, sess.ProjectID, filepath.Join(parent, "shallow"))

	foreign := filepath.Join(t.TempDir(), "foreign")
	recordsHistory(t, foreign, "foreign only")
	foreignID := testdbseed.InsertProjectRoot(t, run.h.DB, uuid.NewString(), foreign)

	// Labels differ from root identities, so neither can stand in for the other.
	for label, where := range map[string]string{
		"alpha": "project_id = '" + sess.ProjectID + "' AND is_primary = 1",
		"beta":  "id = '" + betaID + "'",
		"gamma": "id = '" + foreignID + "'",
	} {
		_, err := run.h.DB.ExecContext(t.Context(), "UPDATE project_roots SET label = ? WHERE "+where, label)
		testutil.FailErr(t, "label "+label, err)
	}
	posted, err := findings.NewSQLStore(run.h.DB).Append(t.Context(), run.session, "coordinator", recordsNote, "tracked.txt", "")
	testutil.FailErr(t, "post finding", err)
	if !posted {
		t.Fatal("finding not posted")
	}
	return r
}

// recordsNote is the session's own record, held in the records database.
const recordsNote = "both roots track one file"

// recordsQuery reads both roots and the session through one connection.
func recordsQuery(main, other string) (attach []string, sql []string) {
	return []string{other + ".db", "records.db"}, []string{
		"SELECT 'main', sha || '|' || subject FROM git_commits ORDER BY sha",
		"SELECT 'other', sha || '|' || subject FROM db1.git_commits ORDER BY sha",
		"SELECT 'team', summary FROM db2.shared_findings",
		"SELECT 'gap', relation || '|' || reason FROM db2.coverage ORDER BY relation, reason",
	}
}

func recordsShellStep(main string, attach, sql []string) wiring.CitableStep {
	var b strings.Builder
	for i, name := range attach {
		fmt.Fprintf(&b, "ATTACH '$db/%s' AS db%d; ", name, i+1)
	}
	return wiring.CitableStep{Command: fmt.Sprintf(`sqlite3 -readonly -separator '~' "$db/%s.db" "%s%s"`, main, b.String(), strings.Join(sql, "; "))}
}

func recordsPythonStep(main string, attach, sql []string) wiring.CitableStep {
	return recordScript(fmt.Sprintf(`import os, sqlite3
db = os.environ["db"]
try:
    con = sqlite3.connect(f"{db}/%s.db")
    for i, name in enumerate(%s):
        con.execute(f"ATTACH DATABASE ? AS db{i + 1}", (f"{db}/{name}",))
    for sql in %s:
        for row in con.execute(sql):
            print("~".join(str(v) for v in row))
except sqlite3.DatabaseError as err:
    print("refused~" + err.host_code)
`, main, pythonList(attach), pythonList(sql)))
}

func pythonList(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = fmt.Sprintf("%q", v)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func recordsRows(stdout string) map[string][]string {
	rows := map[string][]string{}
	for line := range strings.Lines(stdout) {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "~"); ok {
			rows[key] = append(rows[key], value)
		}
	}
	return rows
}

// recordsTurn runs steps as one more turn and returns only their results.
func recordsTurn(t *testing.T, run *secretSinkRun, steps ...wiring.CitableStep) []*wire.ToolResult {
	t.Helper()
	earlier := run.script.Steps
	return runRecordSteps(t, run, slices.Concat(earlier, steps)...)[len(earlier):]
}

// partialStdout returns the rows of a read whose evidence is incomplete, which
// sqlite3 reports as status 3 and Python as a warning.
func partialStdout(t *testing.T, out *wire.ToolResult, tool string) string {
	t.Helper()
	if tool != "command" {
		return completedProbeStdout(t, out, tool)
	}
	result, ok := probeOutcome(t, out)
	if !ok || result.Status != 3 || result.Refusal != nil {
		t.Fatalf("want rows with incomplete evidence, got %+v", result)
	}
	return result.Stdout
}

func sorted(values []string) []string {
	return slices.Sorted(slices.Values(values))
}

// One session reads two roots and its own findings through the commands the
// application builds. Each alias serves its own root on both surfaces, and the
// shallow root says its history is partial.
func TestApplicationRecordsKeepEachRootsRowsApart(t *testing.T) {
	r := newRecordsRoots(t)
	surfaces := []struct {
		tool string
		step func(string, []string, []string) wiring.CitableStep
	}{{"command", recordsShellStep}, {"python", recordsPythonStep}}
	views := []struct {
		main, other string
		want        map[string][]string
	}{
		{"alpha", "beta", map[string][]string{"main": sorted(r.alpha), "other": sorted(r.beta)}},
		{"beta", "alpha", map[string][]string{"main": sorted(r.beta), "other": sorted(r.alpha)}},
	}
	var steps []wiring.CitableStep
	for _, surface := range surfaces {
		for _, view := range views {
			attach, sql := recordsQuery(view.main, view.other)
			steps = append(steps, surface.step(view.main, attach, sql))
		}
	}
	results := recordsTurn(t, r.run, steps...)
	for i, out := range results {
		surface, view := surfaces[i/len(views)], views[i%len(views)]
		got := recordsRows(partialStdout(t, out, surface.tool))
		for key, want := range view.want {
			if !slices.Equal(got[key], want) {
				t.Errorf("%s over %s: %s = %q, want %q", surface.tool, view.main, key, got[key], want)
			}
		}
		if !slices.Equal(got["team"], []string{recordsNote}) {
			t.Errorf("%s over %s: findings = %q", surface.tool, view.main, got["team"])
		}
		if gap := string(recordrelations.GitCommits) + "|" + string(recordrelations.ReasonShallowHistory); !slices.Contains(got["gap"], gap) {
			t.Errorf("%s over %s: coverage %q omits %s", surface.tool, view.main, got["gap"], gap)
		}
	}

	// The program is told about the gap as it reads, even when it stops early,
	// and only by the cursor that met it.
	told := recordsTurn(t, r.run, recordScript(`import os, sqlite3, warnings
db = os.environ["db"]
con = sqlite3.connect(f"{db}/alpha.db")
con.execute("ATTACH DATABASE ? AS db1", (f"{db}/beta.db",))
for name in ("main", "db1"):
    with warnings.catch_warnings(record=True) as seen:
        warnings.simplefilter("always")
        cur = con.execute(f"SELECT sha FROM {name}.git_commits")
        cur.fetchone()
        cur.close()
    print(f"{name}~{cur.incomplete} {len([w for w in seen if w.category is sqlite3.PartialResultWarning])}")

# A warning that stops the statement leaves the connection usable.
with warnings.catch_warnings():
    warnings.simplefilter("error")
    for run in (con.execute, con.cursor().execute):
        try:
            run("SELECT sha FROM db1.git_commits").fetchall()
            print("stopped~no")
        except sqlite3.PartialResultWarning:
            print("stopped~yes")
print("after~" + str(con.execute("SELECT count(*) FROM main.git_commits").fetchone()[0] > 0))
`))
	got := recordsRows(completedProbeStdout(t, told[0], "python"))
	if !slices.Equal(got["main"], []string{"False 0"}) || !slices.Equal(got["db1"], []string{"True 1"}) {
		t.Errorf("cursor incompleteness = %v, want the shallow root's cursor alone", got)
	}
	if !slices.Equal(got["stopped"], []string{"yes", "yes"}) || !slices.Equal(got["after"], []string{"True"}) {
		t.Errorf("warnings as errors = %v, want each read stopped and the connection still usable", got)
	}
}

// A root of another project has no name here, and withdrawing one kind of
// record refuses that kind alone, on both surfaces, until it is given back.
func TestApplicationRecordsWithheldAndRevoked(t *testing.T) {
	r := newRecordsRoots(t)
	approvals := r.run.h.Server.Admin.Settings.Service.Approvals
	root := []string{"SELECT 'main', sha || '|' || subject FROM git_commits ORDER BY sha"}
	session := []string{"SELECT 'team', summary FROM db1.shared_findings"}
	foreign := []string{"SELECT 'main', sha FROM db1.git_commits"}

	refused := func(out *wire.ToolResult, code policycode.Code) {
		t.Helper()
		result, ok := probeOutcome(t, out)
		if !ok || result.Status == 0 || result.Refusal == nil || result.Refusal.Code != code.String() || result.Stdout != "" {
			t.Errorf("want refusal %s, got %+v", code, result)
		}
	}
	pythonRefused := func(out *wire.ToolResult, code policycode.Code) {
		t.Helper()
		got := recordsRows(completedProbeStdout(t, out, "python"))
		if len(got) != 1 || !slices.Equal(got["refused"], []string{code.String()}) {
			t.Errorf("want Python refusal %s alone, got %q", code, got)
		}
	}
	out := recordsTurn(t, r.run, recordsShellStep("alpha", []string{"gamma.db"}, foreign), recordsPythonStep("alpha", []string{"gamma.db"}, foreign))
	refused(out[0], policycode.CommandDatabaseNameUnknown)
	pythonRefused(out[1], policycode.CommandDatabaseNameUnknown)

	before := settings.ApprovalConfig{Posture: approvals.Posture(), Rules: approvals.GlobalRules()}
	revoked := before
	revoked.Rules = append(slices.Clone(before.Rules), settings.ApprovalRule{
		Category: settings.ApprovalCategoryRecords, Pattern: string(recordrelations.CoordinationKind), Effect: settings.ApprovalEffectDeny,
	})
	for _, state := range []struct {
		name  string
		cfg   settings.ApprovalConfig
		reads bool
	}{{"revoked", revoked, false}, {"given back", before, true}} {
		testutil.FailErr(t, state.name, approvals.PutGlobal(state.cfg))
		out := recordsTurn(t, r.run,
			recordsShellStep("alpha", nil, root), recordsPythonStep("alpha", nil, root),
			recordsShellStep("alpha", []string{"records.db"}, session), recordsPythonStep("alpha", []string{"records.db"}, session),
		)
		for i, tool := range []string{"command", "python"} {
			if got := recordsRows(completedProbeStdout(t, out[i], tool))["main"]; !slices.Equal(got, sorted(r.alpha)) {
				t.Errorf("%s: %s lost the root's rows: %q", state.name, tool, got)
			}
			if !state.reads {
				continue
			}
			if got := recordsRows(completedProbeStdout(t, out[i+2], tool))["team"]; !slices.Equal(got, []string{recordsNote}) {
				t.Errorf("%s: %s findings = %q", state.name, tool, got)
			}
		}
		if !state.reads {
			refused(out[2], policycode.CommandRecordsNotAvailable)
			pythonRefused(out[3], policycode.CommandRecordsNotAvailable)
		}
	}
}

// Another agent's text saved to a file is still that agent's text when a later
// call prints the file.
func TestApplicationSavedRecordRowsStayUntrusted(t *testing.T) {
	r := newRecordsRoots(t)
	untrusted := func() bool { return r.run.h.Store.Evidence.SessionUntrustedContent(r.run.session) }

	save := recordsTurn(t, r.run, wiring.CitableStep{Command: `sqlite3 -readonly "$db/records.db" "SELECT summary FROM shared_findings" > saved.txt; cp saved.txt copy.txt`})
	completedProbeStdout(t, save[0], "command")
	if untrusted() {
		t.Fatal("saving the rows counted as reading them")
	}
	show := recordsTurn(t, r.run, wiring.CitableStep{Command: "cat copy.txt"})
	if got := strings.TrimSpace(completedProbeStdout(t, show[0], "command")); got != recordsNote {
		t.Fatalf("saved rows = %q", got)
	}
	if !untrusted() {
		t.Error("the copy of the saved rows lost the untrusted mark")
	}
}

// A program that catches a refused copy still saves nothing it staged, before
// or after the refusal, in the database or in files.
func TestApplicationCaughtCopyRefusalSavesNothing(t *testing.T) {
	r := newRecordsRoots(t)
	_, err := r.run.h.Store.Sessions.SetMode(t.Context(), r.run.session, wire.SessionModeAgent)
	testutil.FailErr(t, "let the session write", err)
	for _, copies := range []bool{false, true} {
		t.Run(fmt.Sprintf("copies=%t", copies), func(t *testing.T) {
			made := filepath.Join(r.run.dir, "made.txt")
			out := recordsTurn(t, r.run, recordScript(fmt.Sprintf(`import os, sqlite3
db = os.environ["db"]
root = sqlite3.connect(f"{db}/alpha.db")
root.execute("CREATE TABLE before_copy(x)")
root.commit()
with open("made.txt", "w") as f:
    f.write("made")
if %s:
    rows = sqlite3.connect(f"{db}/records.db").execute("SELECT summary FROM shared_findings").fetchall()
    assert rows
    try:
        root.execute("CREATE TABLE copied(body)")
        root.executemany("INSERT INTO copied VALUES(?)", rows)
        root.commit()
    except sqlite3.DatabaseError as err:
        print("refused~" + err.host_code)
        root.rollback()
try:
    root.execute("CREATE TABLE after_copy(x)")
    root.commit()
except sqlite3.DatabaseError:
    pass
`, map[bool]string{false: "False", true: "True"}[copies])))
			if copies != strings.Contains(fmt.Sprintf("%+v", out[0]), policycode.CommandRecordsCopyRefused.String()) {
				t.Fatalf("refusal reported=%t, want %t: %+v", !copies, copies, out[0])
			}
			saved := recordsTurn(t, r.run, wiring.CitableStep{Command: `sqlite3 -readonly "$db/alpha.db" "SELECT count(*) FROM sqlite_schema WHERE name IN ('before_copy','copied','after_copy')"`})
			want := "2"
			if copies {
				want = "0"
			}
			if got := strings.TrimSpace(completedProbeStdout(t, saved[0], "command")); got != want {
				t.Errorf("saved tables = %s, want %s", got, want)
			}
			if _, err := os.Stat(made); (err == nil) == copies {
				t.Errorf("file saved = %t, want %t", err == nil, !copies)
			}
			if !copies {
				recordsTurn(t, r.run, wiring.CitableStep{Command: `sqlite3 "$db/alpha.db" "DROP TABLE before_copy; DROP TABLE after_copy"; rm made.txt`})
			}
		})
	}
}

func TestApplicationRecordsListWorkflowTemplates(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	templates, err := workflowcomposition.LoadTemplatesEffective(extpackstest.StockCatalog(t))
	testutil.FailErr(t, "load templates", err)
	var want []string
	for _, template := range templates.List() {
		want = append(want, "template~"+template.ID)
	}
	if len(want) == 0 {
		t.Fatal("the stock catalog has no workflow template")
	}
	results := recordsTurn(t, run, wiring.CitableStep{Command: `sqlite3 -separator '~' "$db/records.db" "SELECT source, id FROM workflows WHERE source = 'template' AND parameters IS NOT NULL ORDER BY id"`})
	if got := strings.Fields(completedProbeStdout(t, results[0], "command")); !slices.Equal(got, sorted(want)) {
		t.Fatalf("templates = %q, want %q", got, sorted(want))
	}
}
