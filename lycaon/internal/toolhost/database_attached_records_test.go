package toolhost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
)

const recordTestSecret = "ghp_Kg5FiiXSE4tj3gDONnze6GMypjsxsCu09Aq3"

// attachedRecordsFixture has two roots whose records name the root they are
// from, behind the real sqlite3 and its own workspace frame.
func attachedRecordsFixture(t *testing.T) *programtest.Fixture {
	t.Helper()
	f, _, _, _ := recordsFixture(t, []string{"one", "two"})
	evidence.ClearUncreditedRecords(f.Session)
	t.Cleanup(func() { evidence.ClearUncreditedRecords(f.Session) })
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		tc.Host.RootRecordReaders = func(rootID, _ string) *recordrelations.Readers {
			return &recordrelations.Readers{
				SourceChanges: func(context.Context, recordrelations.Request) ([]recordrelations.SourceChangesRow, []recordrelations.Incomplete, error) {
					return []recordrelations.SourceChangesRow{{Epoch: "e-" + rootID, Seq: 1, RootId: &rootID, Path: rootID + ".go", Actor: "coordinator", EffectKind: "edit", ChangeClass: "edit", Timestamp: "2026-12-20T00:00:00Z"}}, nil, nil
				},
				GitCommits: func(context.Context, recordrelations.Request) ([]recordrelations.GitCommitsRow, []recordrelations.Incomplete, error) {
					return []recordrelations.GitCommitsRow{{RootId: rootID, Sha: "sha-" + rootID, Subject: "add " + recordTestSecret}},
						[]recordrelations.Incomplete{{Reason: recordrelations.ReasonShallowHistory, Subject: rootID, Count: 1}}, nil
				},
			}
		}
	}
	matcher := &secretmatch.Matcher{}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{Name: "token", Secret: recordTestSecret, RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle, Source: secretmatch.SourceRememberedMatch, NonDisclosable: true}}
	})
	f.Runtime.Projector = captureprojection.New(matcher, nil)
	return f
}

// A record read through an attached database is evidence of that database's
// root. When the read earns no credit, the query offered instead opens the same
// database, and running it earns the credit.
func TestAttachedRootsRecordsAreTheirOwnRoots(t *testing.T) {
	f := attachedRecordsFixture(t)
	attach := `sqlite3 -readonly "$db/one.db" "ATTACH '$db/two.db' AS two; `
	_, delivered := runRecordsCommand(t, f, attach+`SELECT epoch, seq, path FROM two.source_changes"`)
	if len(delivered) != 1 || delivered[0].SourceDelivery == nil || delivered[0].SourceDelivery.Source.SourceID != "record:source_changes/e-r2/1" {
		t.Fatalf("attached read delivered %+v, want the second root's change", delivered)
	}

	uncredited := func(sql string) (evidence.ResolvedUncreditedCitation, string) {
		t.Helper()
		evidence.ClearUncreditedRecords(f.Session)
		out, delivered := runRecordsCommand(t, f, attach+sql+`"`)
		if len(delivered) != 0 {
			t.Fatalf("%s delivered %+v, want no credit", sql, delivered)
		}
		evidence.BindUncreditedCommandHandle(f.Session, out.ProgramID, "command#1")
		root := ""
		got, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#1"}, func(_, rootID string) bool { root = rootID; return true })
		if !ok || got.Reason != "aggregated" {
			t.Fatalf("%s: resolved %+v ok=%v, want aggregated", sql, got, ok)
		}
		return got, root
	}
	got, root := uncredited(`SELECT count(*) FROM two.source_changes`)
	if root != "r2" {
		t.Fatalf("uncredited read belongs to root %q, want r2", root)
	}
	if _, delivered := runRecordsCommand(t, f, got.DirectQuery); len(delivered) != 1 || delivered[0].SourceDelivery.Source.SourceID != "record:source_changes/e-r2/1" {
		t.Fatalf("offered query %q delivered %+v, want the second root's change", got.DirectQuery, delivered)
	}
	if got, _ := uncredited(`SELECT count(*) FROM (SELECT path FROM main.source_changes UNION ALL SELECT path FROM two.source_changes)`); got.DirectQuery != "" {
		t.Fatalf("a read of two roots offered the query of one: %q", got.DirectQuery)
	}

	// Two statements over two folders in one command (in either order) must keep
	// both folders distinct, offer no single query while both remain uncredited,
	// and retain the other folder's note after a credited read in one folder.
	for _, tc := range []struct {
		name        string
		twoCounts   string
		creditOne   string
		wantRoot    string
		wantPin     string
		wantCredit  string
	}{
		{
			name:       "main_then_two_credit_main",
			twoCounts:  `SELECT count(*) FROM main.source_changes; SELECT count(*) FROM two.source_changes`,
			creditOne:  `SELECT epoch, seq, path FROM main.source_changes`,
			wantCredit: "record:source_changes/e-r1/1",
			wantRoot:   "r2",
			wantPin:    "record:source_changes/e-r2/1",
		},
		{
			name:       "two_then_main_credit_two",
			twoCounts:  `SELECT count(*) FROM two.source_changes; SELECT count(*) FROM main.source_changes`,
			creditOne:  `SELECT epoch, seq, path FROM two.source_changes`,
			wantCredit: "record:source_changes/e-r2/1",
			wantRoot:   "r1",
			wantPin:    "record:source_changes/e-r1/1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evidence.ClearUncreditedRecords(f.Session)
			out, delivered := runRecordsCommand(t, f, attach+tc.twoCounts+`"`)
			if len(delivered) != 0 {
				t.Fatalf("%s delivered %+v, want no credit", tc.twoCounts, delivered)
			}
			evidence.BindUncreditedCommandHandle(f.Session, out.ProgramID, "command#1")
			if got, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#1"}, func(string, string) bool { return true }); ok {
				t.Fatalf("two statements over two folders must not offer a single query, got %+v", got)
			}

			_, credited := runRecordsCommand(t, f, attach+tc.creditOne+`"`)
			if len(credited) != 1 || credited[0].SourceDelivery == nil || credited[0].SourceDelivery.Source.SourceID != tc.wantCredit {
				t.Fatalf("credited read delivered %+v, want %s", credited, tc.wantCredit)
			}

			remainingRoot := ""
			got, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{"command#1"}, func(_, rootID string) bool {
				remainingRoot = rootID
				return true
			})
			if !ok || got.Reason != "aggregated" || remainingRoot != tc.wantRoot || got.DirectQuery == "" {
				t.Fatalf("after crediting one folder: got %+v root=%q ok=%v, want %s", got, remainingRoot, ok, tc.wantRoot)
			}
			if _, delivered := runRecordsCommand(t, f, got.DirectQuery); len(delivered) != 1 || delivered[0].SourceDelivery == nil || delivered[0].SourceDelivery.Source.SourceID != tc.wantPin {
				t.Fatalf("offered query %q delivered %+v, want %s", got.DirectQuery, delivered, tc.wantPin)
			}
		})
	}
}

// Status 3 names the reason, and the table that lists the gaps when this
// command can read one.
func TestIncompleteRecordsNameTheirReason(t *testing.T) {
	f := attachedRecordsFixture(t)
	for _, tc := range []struct{ script, table string }{
		{`sqlite3 -readonly "$db/one.db" "SELECT sha FROM git_commits"`, ""},
		{`sqlite3 -readonly "$db/one.db" "ATTACH '$db/records.db' AS r; SELECT sha FROM main.git_commits"`, "r.coverage"},
	} {
		got := callComposedProgram(t, f, tc.script)
		status, meaning, _ := strings.Cut(got.Stderr, "\n")
		if got.Status != 3 || got.Stdout != "sha-r1\n" || !strings.HasSuffix(status, " records_incomplete_reason=shallow_history") {
			t.Fatalf("%s: status=%d stdout=%q stderr=%q", tc.script, got.Status, got.Stdout, got.Stderr)
		}
		if named := strings.Contains(meaning, "coverage`"); named != (tc.table != "") || !strings.Contains(meaning, tc.table) {
			t.Errorf("%s: stderr %q, want the table %q", tc.script, got.Stderr, tc.table)
		}
	}
}

// A record that may be saved is screened when it is first read, when it is
// read through an attached database, and when its saved copy is read later.
func TestSavedRecordsAreScreenedWhenRead(t *testing.T) {
	f := attachedRecordsFixture(t)
	if got := callComposedProgram(t, f, `sqlite3 "$db/one.db" "CREATE TABLE kept AS SELECT sha, subject FROM git_commits"`); got.Refusal != nil {
		t.Fatalf("save: status=%d stderr=%q refusal=%+v", got.Status, got.Stderr, got.Refusal)
	}
	for script, sha := range map[string]string{
		`sqlite3 "$db/one.db" "SELECT sha, subject FROM git_commits"`:                                      "sha-r1",
		`sqlite3 "$db/one.db" "ATTACH '$db/two.db' AS two; SELECT sha, subject FROM two.git_commits"`:      "sha-r2",
		`sqlite3 "$db/one.db" "SELECT sha, subject FROM kept"`:                                             "sha-r1",
		`sqlite3 "$db/two.db" "ATTACH '$db/one.db' AS one; SELECT sha, subject FROM one.kept"`:             "sha-r1",
		`sqlite3 -json "$db/one.db" "SELECT sha, subject FROM kept" | jq -r '.[] | .sha + " " + .subject'`: "sha-r1",
	} {
		got := callComposedProgram(t, f, script)
		if !strings.Contains(got.Stdout, sha) || strings.Contains(got.Stdout, recordTestSecret) {
			t.Errorf("%s: status=%d stdout=%q stderr=%q, want the row without the secret", script, got.Status, got.Stdout, got.Stderr)
		}
	}
}

// versionedFixture records the commands' own file changes in a real ledger and
// serves them as the root's source relations.
func versionedFixture(t *testing.T) *programtest.Fixture {
	t.Helper()
	f, _, _, _ := recordsFixture(t, []string{"root"})
	ledger := f.AttachLedger(t, sourceledger.Timing{})
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		tc.Source.SourceLedger = ledger
		tc.Source.History = tools.SourceHistory{Files: ledger.History, Comparison: ledger.Comparisons, Git: ledger.Git}
		call := *tc
		branch, err := tc.SourceBranch("r1")
		testutil.FailErr(t, "source branch", err)
		tc.Host.RootRecordReaders = func(string, string) *recordrelations.Readers {
			readers := &recordrelations.Readers{}
			sourcerelations.BindRoot(readers, sourcerelations.RootConfig{
				ProjectID: call.Identity.ProjectID, SessionID: call.Identity.SessionID,
				Root: call.Source.Roots[0], AllRoots: call.Source.Roots, Branch: branch,
				WorkspaceKind: call.Source.SourceWorkspaceKind, History: call.Source.History,
				Readable: func(context.Context) (func(string) bool, error) { return func(string) bool { return true }, nil },
			})
			return readers
		}
	}
	return f
}

func runVersioned(t *testing.T, f *programtest.Fixture, script string) command.ProgramOutcome {
	t.Helper()
	got := callComposedProgram(t, f, script)
	if got.Status != 0 || got.Refusal != nil {
		t.Fatalf("%s: status=%d stdout=%q stderr=%q refusal=%+v", script, got.Status, got.Stdout, got.Stderr, got.Refusal)
	}
	return got
}

// A version_id from a records row is one restore_version takes.
func TestARecordedVersionRestoresTheFile(t *testing.T) {
	f := versionedFixture(t)
	runVersioned(t, f, `printf 'one\ntwo\n' > a.txt`)
	runVersioned(t, f, `printf 'one\nTWO\n' > a.txt`)
	id := strings.TrimSpace(runVersioned(t, f, `sqlite3 "$db/root.db" "SELECT version_id FROM source_changes WHERE path = 'a.txt' ORDER BY seq LIMIT 1"`).Stdout)
	restore := &native.RestoreVersionTool{Boundary: f.Boundary}
	raw, err := f.Invoke(t, t.Context(), "restore_version", map[string]any{"path": "a.txt", "version_id": id}, restore.Run)
	testutil.FailErr(t, "restore version "+id, err)
	restored, err := os.ReadFile(filepath.Join(f.Dir, "a.txt"))
	testutil.FailErr(t, "read restored file", err)
	if string(restored) != "one\ntwo\n" {
		t.Errorf("restored %q, want the first version (%s)", restored, raw)
	}
}

// The programs that change a mode or replace a file with a link record the
// class of what they did. A file that a link replaces is removed first, as a
// change of its own, so that it can be brought back.
func TestSourceChangesClassifyWhatTheProgramsDid(t *testing.T) {
	f := versionedFixture(t)
	runVersioned(t, f, `printf 'x\n' > a.txt; printf 'y\n' > b.txt`)
	runVersioned(t, f, `chmod 600 a.txt; ln -sf a.txt b.txt; mv a.txt c.txt; rm c.txt`)
	raw := runVersioned(t, f, `sqlite3 -json "$db/root.db" "SELECT path, from_path, change_class FROM source_changes ORDER BY seq"`).Stdout
	var rows []struct {
		Path  string `json:"path"`
		From  string `json:"from_path"`
		Class string `json:"change_class"`
	}
	testutil.FailErr(t, "decode changes "+raw, json.Unmarshal([]byte(raw), &rows))
	var got []string
	for _, row := range rows {
		got = append(got, row.Class+" "+row.Path)
	}
	want := "create a.txt|create b.txt|permission_change a.txt|delete b.txt|symlink_replace b.txt|rename c.txt|delete c.txt"
	if strings.Join(got, "|") != want {
		t.Errorf("classes %v, want %s", got, want)
	}
}
