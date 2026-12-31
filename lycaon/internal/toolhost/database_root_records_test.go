package toolhost

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/pkg/api"
)

func runGitCommandFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, code, err := gitexec.Run(t.Context(), dir, args, gitexec.Opts{
		Profile: gitexec.ProfileHermetic,
		Identity: &gitexec.Identity{
			Name:      "Fixture Author",
			Email:     "fixture@example.com",
			Timestamp: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC),
		},
		ExtraConfig: []string{"init.defaultBranch=main"},
	})
	testutil.FailErr(t, "git "+strings.Join(args, " "), err)
	if code != 0 {
		t.Fatalf("git %s exited %d: %s", strings.Join(args, " "), code, string(out))
	}
	return strings.TrimSpace(string(out))
}

// TestGitRelationsDivergentWorkerBranchThroughCommandPath proves through the
// real toolhost sqlite3 command path that:
//  1. A coordinator reads the project's physical HEAD and working tree.
//  2. A worker with a divergent worktree (WorkerBranchRoot) reads its own
//     branch commits and status, never the project's physical HEAD.
//  3. A worker whose authoritative worktree is unavailable returns status 3
//     instead of leaking physical HEAD.
func TestGitRelationsDivergentWorkerBranchThroughCommandPath(t *testing.T) {
	f, _, _, _ := recordsFixture(t, []string{"root"})
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{
			ID:             "fixture",
			Tools:          map[string]bool{"command": true},
			CommandEffects: toolcontract.AllCommandEffects(),
			Records:        []recordrelations.Kind{"session", "root"},
		}}
	})

	// Initialize the fixture's primary root as a real Git repository on main.
	projectDir := f.Dir
	runGitCommandFixture(t, projectDir, "init")
	testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(projectDir, "base.txt"), []byte("base\n"), 0o600))
	runGitCommandFixture(t, projectDir, "add", "base.txt")
	runGitCommandFixture(t, projectDir, "commit", "-m", "base commit")

	// Create a divergent linked worktree for the worker on worker-branch.
	workerDir := filepath.Join(t.TempDir(), "worker-wt")
	runGitCommandFixture(t, projectDir, "worktree", "add", "-b", "worker-branch", workerDir)
	testutil.FailErr(t, "write worker file", os.WriteFile(filepath.Join(workerDir, "worker.txt"), []byte("worker\n"), 0o600))
	runGitCommandFixture(t, workerDir, "add", "worker.txt")
	runGitCommandFixture(t, workerDir, "commit", "-m", "worker divergent commit")
	workerSHA := runGitCommandFixture(t, workerDir, "rev-parse", "HEAD")
	testutil.FailErr(t, "write worker dirty", os.WriteFile(filepath.Join(workerDir, "worker_dirty.txt"), []byte("dirty\n"), 0o600))

	// Advance physical HEAD on main independently.
	testutil.FailErr(t, "write main file", os.WriteFile(filepath.Join(projectDir, "main.txt"), []byte("main\n"), 0o600))
	runGitCommandFixture(t, projectDir, "add", "main.txt")
	runGitCommandFixture(t, projectDir, "commit", "-m", "main divergent commit")
	mainSHA := runGitCommandFixture(t, projectDir, "rev-parse", "HEAD")
	testutil.FailErr(t, "write main dirty", os.WriteFile(filepath.Join(projectDir, "main_dirty.txt"), []byte("dirty\n"), 0o600))

	baseConfigure := f.Configure
	bindGit := func(tc *tools.ToolContext) {
		call := *tc
		tc.Host.RootRecordReaders = func(rootID, _ string) *recordrelations.Readers {
			readers := &recordrelations.Readers{}
			for _, root := range call.Source.Roots {
				if root.ID != rootID {
					continue
				}
				sourcerelations.BindGit(t.Context(), readers, call, root, func(ctx context.Context) (func(string) bool, error) {
					scope, err := f.Boundary.CompileReadScope(ctx, root.Path, call.ProfileID())
					return func(rel string) bool { return scope.Filter(rel, false) }, err
				})
			}
			return readers
		}
	}

	t.Run("coordinator_sees_main", func(t *testing.T) {
		f.Configure = func(tc *tools.ToolContext) {
			baseConfigure(tc)
			bindGit(tc)
		}
		got := callComposedProgram(t, f, `sqlite3 -readonly "$db/root.db" "SELECT c.sha, r.name FROM git_commits c JOIN git_refs r ON c.root_id = r.root_id AND c.sha = r.sha WHERE r.is_head; SELECT path FROM git_status"`)
		if got.Status != 0 {
			t.Fatalf("coordinator query status=%d stderr=%q stdout=%q", got.Status, got.Stderr, got.Stdout)
		}
		wantJoined := mainSHA + "|refs/heads/main"
		if !strings.Contains(got.Stdout, wantJoined) || strings.Contains(got.Stdout, workerSHA) {
			t.Fatalf("coordinator composed join mismatch: got %q, want %q without workerSHA %s", got.Stdout, wantJoined, workerSHA)
		}
		if !strings.Contains(got.Stdout, "main_dirty.txt") || strings.Contains(got.Stdout, "worker_dirty.txt") {
			t.Fatalf("coordinator status mismatch: got %q", got.Stdout)
		}
	})

	t.Run("divergent_worker_sees_worker_worktree_history_and_status", func(t *testing.T) {
		f.Configure = func(tc *tools.ToolContext) {
			baseConfigure(tc)
			tc.Identity.WorkerJobID = "job-w1"
			tc.Source.SourceWorkspaceKind = api.SourceWorkspaceKindWorker
			tc.Source.WorkerBranchRoot = workerDir
			tc.Source.BranchWorkspace = writeLegWorkspace{}
			bindGit(tc)
		}
		got := callComposedProgram(t, f, `sqlite3 -readonly "$db/root.db" "SELECT sha FROM git_commits; SELECT path FROM git_status"`)
		if got.Status != 0 {
			t.Fatalf("worker query status=%d refusal=%+v stderr=%q stdout=%q", got.Status, got.Refusal, got.Stderr, got.Stdout)
		}
		if !strings.Contains(got.Stdout, workerSHA) || strings.Contains(got.Stdout, mainSHA) {
			t.Fatalf("worker commits mismatch: got %q, want workerSHA %s without mainSHA %s", got.Stdout, workerSHA, mainSHA)
		}
		if !strings.Contains(got.Stdout, "worker_dirty.txt") || strings.Contains(got.Stdout, "main_dirty.txt") {
			t.Fatalf("worker status mismatch: got %q", got.Stdout)
		}
	})

	t.Run("worker_with_unavailable_worktree_marks_incomplete_and_never_leaks_physical_head", func(t *testing.T) {
		f.Configure = func(tc *tools.ToolContext) {
			baseConfigure(tc)
			tc.Identity.WorkerJobID = "job-w2"
			tc.Source.SourceWorkspaceKind = api.SourceWorkspaceKindWorker
			tc.Source.WorkerBranchRoot = ""
			bindGit(tc)
		}
		got := callComposedProgram(t, f, `sqlite3 -readonly "$db/root.db" "SELECT sha FROM git_commits"`)
		if got.Status != 3 {
			t.Fatalf("unavailable worker view status=%d stderr=%q stdout=%q, want status=3", got.Status, got.Stderr, got.Stdout)
		}
		if strings.Contains(got.Stdout, mainSHA) {
			t.Fatalf("unavailable worker view leaked physical HEAD %s: %q", mainSHA, got.Stdout)
		}
	})
}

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
					return []recordrelations.SourceChangesRow{{Epoch: "e-" + rootID, Seq: 1, RootId: &rootID, Path: rootID + ".go", Actor: "coordinator", EffectKind: api.SourceChangeOpWrite, ChangeClass: "edit", Timestamp: "2026-12-20T00:00:00Z"}}, nil, nil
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
	scRel, _ := recordrelations.Lookup("source_changes")
	got, root := uncredited(`SELECT count(*) FROM two.source_changes`)
	if root != "r2" {
		t.Fatalf("uncredited read belongs to root %q, want r2", root)
	}
	direct := shell.DirectRecordQuery(scRel, scRel.Database, got.Database)
	if _, delivered := runRecordsCommand(t, f, direct); len(delivered) != 1 || delivered[0].SourceDelivery.Source.SourceID != "record:source_changes/e-r2/1" {
		t.Fatalf("offered query %q delivered %+v, want the second root's change", direct, delivered)
	}
	if got, _ := uncredited(`SELECT count(*) FROM (SELECT path FROM main.source_changes UNION ALL SELECT path FROM two.source_changes)`); got.Database != "" {
		t.Fatalf("a read of two roots offered the database of one: %q", got.Database)
	}

	// Two statements over two folders in one command (in either order) must keep
	// both folders distinct, offer no single query while both remain uncredited,
	// and retain the other folder's note after a credited read in one folder.
	for _, tc := range []struct {
		name       string
		twoCounts  string
		creditOne  string
		wantRoot   string
		wantPin    string
		wantCredit string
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
			if !ok || got.Reason != "aggregated" || remainingRoot != tc.wantRoot || got.Database == "" {
				t.Fatalf("after crediting one folder: got %+v root=%q ok=%v, want %s", got, remainingRoot, ok, tc.wantRoot)
			}
			remQuery := shell.DirectRecordQuery(scRel, scRel.Database, got.Database)
			if _, delivered := runRecordsCommand(t, f, remQuery); len(delivered) != 1 || delivered[0].SourceDelivery == nil || delivered[0].SourceDelivery.Source.SourceID != tc.wantPin {
				t.Fatalf("offered query %q delivered %+v, want %s", remQuery, delivered, tc.wantPin)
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
