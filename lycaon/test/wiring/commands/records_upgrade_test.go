package commands

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// unanswered are the relations the application has no reader for yet. Reading
// one is refused, never answered with no rows.
var unanswered = []recordrelations.Name{
	recordrelations.CommandResults, recordrelations.Diagnostics, recordrelations.EndpointReadiness, recordrelations.Grants,
	recordrelations.HeldCalls, recordrelations.HostResources, recordrelations.ListeningPorts, recordrelations.MessageParts,
	recordrelations.Messages, recordrelations.ObservationLines, recordrelations.Observations, recordrelations.Processes,
	recordrelations.SandboxRoots, recordrelations.SystemInfo,
}

// everyRelation reads each relation from its own database and prints the
// columns it answered with, or the code it was refused with.
func everyRelation(root string) (steps []wiring.CitableStep, want map[string][]string) {
	want = map[string][]string{}
	var reads []string
	for _, rel := range recordrelations.All() {
		query, db := rel.Example(), root
		if query == "" {
			query = "SELECT * FROM " + string(rel.Name)
		}
		if rel.Database == recordrelations.RecordsDatabase {
			db = "records"
		}
		reads = append(reads, fmt.Sprintf("(%q, %q, %q)", rel.Name, db, query))
		want[string(rel.Name)] = []string{strings.Join(rel.Columns, ",")}
		if slices.Contains(unanswered, rel.Name) {
			want[string(rel.Name)] = []string{policycode.CommandDatabaseStopped.String()}
		}
	}
	// A script's delivered output is bounded, so the relations take turns.
	for batch := range slices.Chunk(reads, 10) {
		steps = append(steps, recordScript(`import os, sqlite3
db = os.environ["db"]
for name, where, sql in [`+strings.Join(batch, ", ")+`]:
    con = sqlite3.connect(f"{db}/{where}.db")
    try:
        cur = con.execute(sql)
        cur.fetchall()
        print(name + "~" + ",".join(c[0] for c in cur.description))
    except sqlite3.DatabaseError as err:
        print(name + "~" + err.host_code)
    con.close()
`))
	}
	return steps, want
}

func wantEveryRelation(t *testing.T, run *secretSinkRun, root string) {
	t.Helper()
	steps, want := everyRelation(root)
	got := map[string][]string{}
	for _, out := range recordsTurn(t, run, steps...) {
		maps.Copy(got, recordsRows(completedProbeStdout(t, out, "python")))
	}
	for name, columns := range want {
		joinsWant(t, name, got[name], columns...)
	}
}

// Every relation the application reads answers from its own database, on a
// new store and on one a released version wrote. The released store's history
// reads back as that version recorded it.
func TestApplicationRelationsOnNewAndReleasedStores(t *testing.T) {
	t.Run("new", func(t *testing.T) {
		r := newRecordsRoots(t)
		wantEveryRelation(t, r.run, "alpha")
	})
	t.Run("released", func(t *testing.T) {
		store := newReleasedStore(t)
		script := &wiring.CitableScriptLLM{}
		h := wiring.BuildForTestAt(t, store.dir, wiring.WithLLMClient(script))
		sess, err := h.Store.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: store.projectID}, store.projectID)
		testutil.FailErr(t, "create session", err)
		wiring.AttachDefaultAmbient(t, h, t.Context(), sess.ID)
		h.SeedProgress(t, t.Context(), sess.ID)
		run := &secretSinkRun{h: h, session: sess.ID, dir: store.root, script: script}
		requirePythonHTTPRuntime(t, run)
		wantEveryRelation(t, run, store.label)

		reads := []string{
			"SELECT 'change', root_id || '|' || path || '|' || version_id || '|' || actor FROM source_changes ORDER BY seq",
			"SELECT 'line', path || '|' || start_line || '|' || end_line || '|' || actor FROM source_lines ORDER BY path",
		}
		out := recordsTurn(t, run, recordsShellStep(store.label, nil, reads), recordsPythonStep(store.label, nil, reads))
		for i, tool := range []string{"command", "python"} {
			got := recordsRows(completedProbeStdout(t, out[i], tool))
			joinsWant(t, tool+": recorded changes", got["change"], store.changes...)
			joinsWant(t, tool+": recorded lines", got["line"], store.lines...)
		}

		// The retained session still reads its own turn.
		script.Steps = append(script.Steps, recordsShellStep("records", nil, []string{
			"SELECT 'run', id || '|' || workflow_id FROM workflow_run_details",
		}))
		_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), store.sessionID, "Read the earlier turn")
		testutil.FailErr(t, "continue the retained session", err)
		messages, err := h.Store.Transcript.GetMessages(t.Context(), store.sessionID)
		testutil.FailErr(t, "load transcript", err)
		var last *wire.ToolResult
		for _, msg := range messages {
			if msg.ToolResult != nil {
				last = msg.ToolResult
			}
		}
		if last == nil {
			t.Fatal("the retained session ran no command")
		}
		got := recordsRows(completedProbeStdout(t, last, "command"))
		if !slices.Contains(got["run"], store.workflowRun) {
			t.Errorf("workflow runs = %q, want %s", got["run"], store.workflowRun)
		}
	})
}

// releasedStore is a store a released version wrote, with what it held read
// straight from its tables before the upgrade.
type releasedStore struct {
	dir, root, label     string
	projectID, sessionID string
	changes, lines       []string
	workflowRun          string
}

func newReleasedStore(t *testing.T) releasedStore {
	t.Helper()
	corpus := filepath.Join(configlayout.FindModuleRoot(), "testdata", "upgrade-corpus", "1.0.2")
	s := releasedStore{dir: gitrepo.CanonicalDir(t.TempDir()), root: gitrepo.CanonicalDir(t.TempDir())}
	materializeUpgradeCorpusData(t, corpus, s.dir, "wiring-test.db")
	testutil.FailErr(t, "restore the project folder", os.CopyFS(s.root, os.DirFS(filepath.Join(corpus, "project-root"))))

	raw, err := os.ReadFile(filepath.Join(corpus, "MANIFEST.json"))
	testutil.FailErr(t, "read manifest", err)
	var manifest struct {
		ProjectID string `json:"project_id"`
		SessionID string `json:"session_id"`
	}
	testutil.FailErr(t, "decode manifest", json.Unmarshal(raw, &manifest))
	s.projectID, s.sessionID = manifest.ProjectID, manifest.SessionID

	before, err := sql.Open("sqlite", filepath.Join(s.dir, "wiring-test.db"))
	testutil.FailErr(t, "open released store", err)
	defer func() { testutil.FailErr(t, "close released store", before.Close()) }()
	list := func(query string, args ...any) []string {
		t.Helper()
		rows, err := before.QueryContext(t.Context(), query, args...)
		testutil.FailErr(t, "read released store", err)
		defer func() { _ = rows.Close() }()
		var out []string
		for rows.Next() {
			var v string
			testutil.FailErr(t, "scan released row", rows.Scan(&v))
			out = append(out, v)
		}
		testutil.FailErr(t, "read released rows", rows.Err())
		if len(out) == 0 {
			t.Fatalf("released store holds nothing for %s", query)
		}
		return out
	}
	s.changes = list("SELECT e.root_id || '|' || e.path || '|' || e.after_version_id || '|' || o.origin FROM source_effects e JOIN source_operations o ON o.id = e.operation_id WHERE e.project_id = ? ORDER BY e.ordinal", s.projectID)
	s.lines = list("SELECT e.path || '|' || a.start_line || '|' || a.end_line || '|' || o.origin FROM source_line_attr a JOIN source_effects e ON e.id = a.effect_id JOIN source_operations o ON o.id = e.operation_id WHERE a.project_id = ? ORDER BY e.path", s.projectID)
	s.workflowRun = list("SELECT id || '|' || workflow_id FROM workflow_runs WHERE session_id = ?", s.sessionID)[0]
	s.label = list("SELECT label FROM project_roots WHERE project_id = ?", s.projectID)[0]
	_, err = before.ExecContext(t.Context(), "UPDATE project_roots SET path = ? WHERE project_id = ?", s.root, s.projectID)
	testutil.FailErr(t, "place the project folder", err)
	return s
}
