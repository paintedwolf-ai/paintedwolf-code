package gitrelations_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFilteredSHAParity(t *testing.T) {
	repoDir := t.TempDir()
	runGitFixture(t, repoDir, "init")
	writeFixtureFile(t, filepath.Join(repoDir, "sub", "base.txt"), []byte("base\n"))
	runGitFixture(t, repoDir, "add", ".")
	runGitFixture(t, repoDir, "commit", "-m", "base commit")
	baseSHA := runGitFixture(t, repoDir, "rev-parse", "HEAD")

	// Divergent branch B.
	runGitFixture(t, repoDir, "checkout", "-b", "branch-b")
	writeFixtureFile(t, filepath.Join(repoDir, "sub", "b.txt"), []byte("only on b\n"))
	runGitFixture(t, repoDir, "add", ".")
	runGitFixture(t, repoDir, "commit", "-m", "branch b commit")
	branchBSHA := runGitFixture(t, repoDir, "rev-parse", "HEAD")

	// Main branch A.
	runGitFixture(t, repoDir, "checkout", "main")
	writeFixtureFile(t, filepath.Join(repoDir, "sub", "a.txt"), []byte("only on a\n"))
	runGitFixture(t, repoDir, "add", ".")
	runGitFixture(t, repoDir, "commit", "-m", "main a commit")
	mainSHA := runGitFixture(t, repoDir, "rev-parse", "HEAD")

	cases := []struct {
		name      string
		cfg       gitrelations.Config
		reachable string
		divergent string
	}{
		{
			name:      "attached_main",
			cfg:       gitrelations.Config{RootID: "r-main", RootDir: repoDir},
			reachable: mainSHA,
			divergent: branchBSHA,
		},
		{
			name:      "explicit_actor_branch_differs_from_physical_head",
			cfg:       gitrelations.Config{RootID: "r-branch-b", RootDir: repoDir, BranchRef: "refs/heads/branch-b"},
			reachable: branchBSHA,
			divergent: mainSHA,
		},
		{
			name:      "subdirectory_root",
			cfg:       gitrelations.Config{RootID: "r-sub", RootDir: filepath.Join(repoDir, "sub")},
			reachable: mainSHA,
			divergent: branchBSHA,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := gitrelations.NewReader(tc.cfg)

			// Full scan vs filtered canonical reachable SHA must match identically.
			allCommits, _, err := r.Commits(t.Context(), recordrelations.Request{})
			testutil.FailErr(t, "full commits", err)
			filteredCommits, _, err := r.Commits(t.Context(), recordrelations.Request{Equal: map[string]any{"sha": tc.reachable}})
			testutil.FailErr(t, "filtered reachable commit", err)
			if len(filteredCommits) != 1 || filteredCommits[0].Sha != tc.reachable {
				t.Fatalf("filtered reachable commit = %+v, want sha %s", filteredCommits, tc.reachable)
			}
			var foundInFull bool
			for _, c := range allCommits {
				if c.Sha == tc.reachable {
					foundInFull = true
				}
				if c.Sha == tc.divergent {
					t.Fatalf("divergent commit %s appeared in full scan", tc.divergent)
				}
			}
			if !foundInFull {
				t.Fatalf("reachable commit %s absent from full scan", tc.reachable)
			}

			// Divergent branch SHA must return 0 rows on filtered Commits and CommitFiles.
			divCommits, _, err := r.Commits(t.Context(), recordrelations.Request{Equal: map[string]any{"sha": tc.divergent}})
			testutil.FailErr(t, "filtered divergent commit", err)
			divFiles, _, err := r.CommitFiles(t.Context(), recordrelations.Request{Equal: map[string]any{"sha": tc.divergent}})
			testutil.FailErr(t, "filtered divergent commit files", err)
			if len(divCommits) != 0 || len(divFiles) != 0 {
				t.Fatalf("divergent SHA leaked: commits=%d files=%d, want 0/0", len(divCommits), len(divFiles))
			}

			// Abbreviated SHA must return 0 rows (same as SQLite binary equality on full scan).
			abbrev := tc.reachable[:7]
			abbrevCommits, _, err := r.Commits(t.Context(), recordrelations.Request{Equal: map[string]any{"sha": abbrev}})
			testutil.FailErr(t, "abbreviated commit", err)
			abbrevFiles, _, err := r.CommitFiles(t.Context(), recordrelations.Request{Equal: map[string]any{"sha": abbrev}})
			testutil.FailErr(t, "abbreviated commit files", err)
			if len(abbrevCommits) != 0 || len(abbrevFiles) != 0 {
				t.Fatalf("abbreviated SHA %q returned commits=%d files=%d, want 0/0", abbrev, len(abbrevCommits), len(abbrevFiles))
			}

			// Filtered CommitFiles for baseSHA matches full CommitFiles filtered by baseSHA.
			allFiles, _, err := r.CommitFiles(t.Context(), recordrelations.Request{})
			testutil.FailErr(t, "full commit files", err)
			filteredFiles, _, err := r.CommitFiles(t.Context(), recordrelations.Request{Equal: map[string]any{"sha": baseSHA}})
			testutil.FailErr(t, "filtered base commit files", err)
			var wantBase []recordrelations.GitCommitFilesRow
			for _, f := range allFiles {
				if f.Sha == baseSHA {
					wantBase = append(wantBase, f)
				}
			}
			if len(filteredFiles) != len(wantBase) || len(filteredFiles) != 1 || filteredFiles[0].Path != wantBase[0].Path {
				t.Fatalf("baseSHA commit files parity mismatch: filtered=%+v full=%+v", filteredFiles, wantBase)
			}
		})
	}

	t.Run("detached_head_parity", func(t *testing.T) {
		detDir := t.TempDir()
		runGitFixture(t, detDir, "init")
		writeFixtureFile(t, filepath.Join(detDir, "f.txt"), []byte("1\n"))
		runGitFixture(t, detDir, "add", "f.txt")
		runGitFixture(t, detDir, "commit", "-m", "c1")
		c1 := runGitFixture(t, detDir, "rev-parse", "HEAD")
		writeFixtureFile(t, filepath.Join(detDir, "f.txt"), []byte("2\n"))
		runGitFixture(t, detDir, "add", "f.txt")
		runGitFixture(t, detDir, "commit", "-m", "c2")
		c2 := runGitFixture(t, detDir, "rev-parse", "HEAD")
		runGitFixture(t, detDir, "checkout", "--detach", c1)

		r := gitrelations.NewReader(gitrelations.Config{RootID: "r-det", RootDir: detDir})
		// c2 is not reachable from detached HEAD at c1.
		gotC2, _, err := r.Commits(t.Context(), recordrelations.Request{Equal: map[string]any{"sha": c2}})
		testutil.FailErr(t, "detached c2 lookup", err)
		gotC1, _, err := r.Commits(t.Context(), recordrelations.Request{Equal: map[string]any{"sha": c1}})
		testutil.FailErr(t, "detached c1 lookup", err)
		if len(gotC2) != 0 || len(gotC1) != 1 || gotC1[0].Sha != c1 {
			t.Fatalf("detached parity mismatch: c2=%d c1=%+v", len(gotC2), gotC1)
		}
	})
}

func TestBoundedAcquisitionAndBudgets(t *testing.T) {
	t.Run("single_large_commit_sha_fast_path_and_path_narrowing", func(t *testing.T) {
		repoDir := t.TempDir()
		runGitFixture(t, repoDir, "init")
		for i := range 6 {
			writeFixtureFile(t, filepath.Join(repoDir, fmt.Sprintf("f%d.txt", i)), []byte("content\n"))
		}
		runGitFixture(t, repoDir, "add", ".")
		runGitFixture(t, repoDir, "commit", "-m", "large commit")
		sha := runGitFixture(t, repoDir, "rev-parse", "HEAD")

		bounded := gitrelations.NewReader(gitrelations.Config{
			RootID:            "r-large",
			RootDir:           repoDir,
			MaxCommitFileRows: 3,
		})
		readers := &recordrelations.Readers{}
		bounded.Bind(readers)
		broker := &testRootBroker{
			roots: map[string]*testRootEntry{"root.db": {rootID: "r-large", readers: readers}},
		}

		// Even with sha pinned, exceeding MaxCommitFileRows stops with BudgetExceeded.
		var stdout, stderr bytes.Buffer
		_, err := shell.Run(t.Context(), shell.Invocation{
			Args:   []string{"-readonly", "root.db", "SELECT path FROM git_commit_files WHERE sha = '" + sha + "'"},
			Stdout: &stdout,
			Stderr: &stderr,
			Broker: broker,
			Budget: testBudget{},
		})
		if shell.Kind(err) != shell.BudgetExceeded {
			t.Fatalf("single large commit kind = %q (%v), want %q", shell.Kind(err), err, shell.BudgetExceeded)
		}
		_, _, err = readers.GitCommitFiles(t.Context(), recordrelations.Request{Equal: map[string]any{"sha": sha}})
		if limit, ok := errors.AsType[*recordrelations.WorkLimitError](err); !ok || !slices.Equal(limit.NarrowBy, []string{"path"}) {
			t.Fatalf("pinned commit limit = %+v (%v), want path as the only filter left", limit, err)
		}

		// Narrowing with path stays within budget and succeeds.
		stdout.Reset()
		res, err := shell.Run(t.Context(), shell.Invocation{
			Args:   []string{"-readonly", "root.db", "SELECT path FROM git_commit_files WHERE sha = '" + sha + "' AND path = 'f2.txt'"},
			Stdout: &stdout,
			Stderr: &stderr,
			Broker: broker,
			Budget: testBudget{},
		})
		testutil.FailErr(t, "narrowed large commit", err)
		if res.Status != 0 || strings.TrimSpace(stdout.String()) != "f2.txt" {
			t.Fatalf("narrowed large commit status=%d out=%q", res.Status, stdout.String())
		}
	})

	t.Run("broad_status_and_refs_budget_stops_and_narrowing", func(t *testing.T) {
		repoDir := t.TempDir()
		runGitFixture(t, repoDir, "init")
		writeFixtureFile(t, filepath.Join(repoDir, "base.txt"), []byte("base\n"))
		runGitFixture(t, repoDir, "add", "base.txt")
		runGitFixture(t, repoDir, "commit", "-m", "base")
		for i := range 5 {
			runGitFixture(t, repoDir, "branch", fmt.Sprintf("b%d", i))
			runGitFixture(t, repoDir, "branch", fmt.Sprintf("team/%d", i))
			writeFixtureFile(t, filepath.Join(repoDir, fmt.Sprintf("dirty%d.txt", i)), []byte("dirty\n"))
		}

		bounded := gitrelations.NewReader(gitrelations.Config{
			RootID:           "r-broad",
			RootDir:          repoDir,
			MaxRefs:          2,
			MaxStatusEntries: 2,
		})

		readers := &recordrelations.Readers{}
		bounded.Bind(readers)
		_, _, refsErr := readers.GitRefs(t.Context(), recordrelations.Request{})
		_, _, statusErr := readers.GitStatus(t.Context(), recordrelations.Request{})
		for _, tc := range []struct {
			relation recordrelations.Name
			err      error
			narrow   []string
		}{{"git_refs", refsErr, []string{"name"}}, {"git_status", statusErr, []string{"path"}}} {
			limit, ok := errors.AsType[*recordrelations.WorkLimitError](tc.err)
			if !ok || limit.Relation != tc.relation || !slices.Equal(limit.NarrowBy, tc.narrow) || shell.Kind(tc.err) != shell.BudgetExceeded {
				t.Fatalf("%s limit = %+v (%v), want filters %v", tc.relation, limit, tc.err, tc.narrow)
			}
		}

		if _, _, err := bounded.Refs(t.Context(), recordrelations.Request{}); !errors.Is(err, gitrelations.ErrWorkBudget) {
			t.Fatalf("broad refs err = %v, want ErrWorkBudget", err)
		}
		narrowRef, _, err := bounded.Refs(t.Context(), recordrelations.Request{Equal: map[string]any{"name": "refs/heads/b1"}})
		testutil.FailErr(t, "narrowed ref", err)
		if len(narrowRef) != 1 || narrowRef[0].Name != "refs/heads/b1" {
			t.Fatalf("narrowed ref = %+v", narrowRef)
		}
		above, _, err := bounded.Refs(t.Context(), recordrelations.Request{Equal: map[string]any{"name": "refs/heads/team"}})
		testutil.FailErr(t, "name above several refs", err)
		if len(above) != 0 {
			t.Fatalf("refs named refs/heads/team = %+v, want none", above)
		}

		if _, _, err := bounded.Status(t.Context(), recordrelations.Request{}); !errors.Is(err, gitrelations.ErrWorkBudget) {
			t.Fatalf("broad status err = %v, want ErrWorkBudget", err)
		}
		narrowStatus, _, err := bounded.Status(t.Context(), recordrelations.Request{Equal: map[string]any{"path": "dirty1.txt"}})
		testutil.FailErr(t, "narrowed status", err)
		if len(narrowStatus) != 1 || narrowStatus[0].Path != "dirty1.txt" {
			t.Fatalf("narrowed status = %+v", narrowStatus)
		}
	})
}

// Every work limit on every Git relation either names filters that literally
// make the query succeed when added, or suggests nothing when no filter helps.
func assertGitWorkLimit(t *testing.T, cfg gitrelations.Config, sql string, rel recordrelations.Name, wantFilters []string, filterValues map[string]string) {
	t.Helper()
	runSQL := func(query string) (string, error) {
		readers := &recordrelations.Readers{}
		gitrelations.NewReader(cfg).Bind(readers)
		var stdout, stderr bytes.Buffer
		_, err := shell.Run(t.Context(), shell.Invocation{
			Args:   []string{"-readonly", "root.db", query},
			Stdout: &stdout,
			Stderr: &stderr,
			Broker: &testRootBroker{roots: map[string]*testRootEntry{"root.db": {rootID: cfg.RootID, readers: readers}}},
			Budget: testBudget{},
		})
		return strings.TrimSpace(stdout.String()), err
	}

	_, err := runSQL(sql)
	if shell.Kind(err) != shell.BudgetExceeded {
		t.Fatalf("%s: kind=%q (%v), want %q", sql, shell.Kind(err), err, shell.BudgetExceeded)
	}
	limit, hasLimit := errors.AsType[*recordrelations.WorkLimitError](err)
	if len(wantFilters) == 0 {
		if hasLimit && len(limit.NarrowBy) > 0 {
			t.Fatalf("%s: suggested filters %v, want none", sql, limit.NarrowBy)
		}
		return
	}
	if !hasLimit || limit.Relation != rel || !slices.Equal(limit.NarrowBy, wantFilters) {
		t.Fatalf("%s: limit=%+v (%v), want relation=%s filters=%v", sql, limit, err, rel, wantFilters)
	}
	conj := " WHERE "
	if strings.Contains(strings.ToUpper(sql), " WHERE ") {
		conj = " AND "
	}
	for _, col := range limit.NarrowBy {
		val, ok := filterValues[col]
		if !ok {
			t.Fatalf("missing test filter value for %s", col)
		}
		narrowed := sql + conj + col + " = '" + val + "'"
		out, err := runSQL(narrowed)
		if err != nil {
			t.Fatalf("following advice %q failed: %v", narrowed, err)
		}
		if out == "" {
			t.Fatalf("following advice %q returned no rows", narrowed)
		}
	}
}

func TestWorkLimitAdviceForCommitsAndCommitFiles(t *testing.T) {
	t.Run("git_commits_limits_suggest_nothing", func(t *testing.T) {
		repoDir := t.TempDir()
		runGitFixture(t, repoDir, "init")
		writeFixtureFile(t, filepath.Join(repoDir, "a.txt"), []byte("a\n"))
		runGitFixture(t, repoDir, "add", "a.txt")
		runGitFixture(t, repoDir, "commit", "-m", strings.Repeat("x", 400))
		sha := runGitFixture(t, repoDir, "rev-parse", "HEAD")

		// Output byte cap on pinned sha: no filter lowers a single commit's log.
		assertGitWorkLimit(t, gitrelations.Config{
			RootID: "r1", RootDir: repoDir, MaxOutputBytes: 120,
		}, "SELECT sha FROM git_commits WHERE sha = '"+sha+"'", "git_commits", nil, nil)

		// Per-statement commit work cap on pinned sha in a join: no filter helps.
		for i := range 3 {
			writeFixtureFile(t, filepath.Join(repoDir, "a.txt"), fmt.Appendf(nil, "%d\n", i))
			runGitFixture(t, repoDir, "add", "a.txt")
			runGitFixture(t, repoDir, "commit", "-m", fmt.Sprintf("c%d", i))
		}
		assertGitWorkLimit(t, gitrelations.Config{
			RootID: "r1", RootDir: repoDir, MaxCommitFilesWork: 2,
		}, "SELECT c2.sha FROM git_commits c1 CROSS JOIN git_commits c2 ON c2.sha = c1.sha", "git_commits", nil, nil)
	})

	t.Run("git_commit_files_limits", func(t *testing.T) {
		repoDir := t.TempDir()
		runGitFixture(t, repoDir, "init")
		writeFixtureFile(t, filepath.Join(repoDir, "rare.txt"), []byte("rare\n"))
		runGitFixture(t, repoDir, "add", "rare.txt")
		runGitFixture(t, repoDir, "commit", "-m", "rare commit")
		rareSHA := runGitFixture(t, repoDir, "rev-parse", "HEAD")

		for i := range 8 {
			writeFixtureFile(t, filepath.Join(repoDir, "common.txt"), fmt.Appendf(nil, "%d\n", i))
			runGitFixture(t, repoDir, "add", "common.txt")
			runGitFixture(t, repoDir, "commit", "-m", fmt.Sprintf("common %d", i))
		}
		commonSHA := runGitFixture(t, repoDir, "rev-parse", "HEAD")

		// Unpinned MaxCommitFilesWork -> sha or path both succeed.
		assertGitWorkLimit(t, gitrelations.Config{
			RootID: "r1", RootDir: repoDir, MaxCommitFilesWork: 2,
		}, "SELECT path FROM git_commit_files", "git_commit_files", []string{"sha", "path"}, map[string]string{
			"sha": rareSHA, "path": "rare.txt",
		})

		// Path-filtered MaxCommitFilesWork -> only sha remains and succeeds.
		assertGitWorkLimit(t, gitrelations.Config{
			RootID: "r1", RootDir: repoDir, MaxCommitFilesWork: 2,
		}, "SELECT path FROM git_commit_files WHERE path = 'common.txt'", "git_commit_files", []string{"sha"}, map[string]string{
			"sha": commonSHA,
		})

		// Unpinned rev-list MaxOutputBytes -> sha or path both succeed.
		assertGitWorkLimit(t, gitrelations.Config{
			RootID: "r1", RootDir: repoDir, MaxOutputBytes: 200,
		}, "SELECT path FROM git_commit_files", "git_commit_files", []string{"sha", "path"}, map[string]string{
			"sha": rareSHA, "path": "rare.txt",
		})

		// Unpinned MaxCommitFileRows -> sha or path both succeed.
		assertGitWorkLimit(t, gitrelations.Config{
			RootID: "r1", RootDir: repoDir, MaxCommitFileRows: 3,
		}, "SELECT path FROM git_commit_files", "git_commit_files", []string{"sha", "path"}, map[string]string{
			"sha": rareSHA, "path": "rare.txt",
		})

		// Pinned sha in a join hitting MaxCommitFilesWork -> no filter helps.
		assertGitWorkLimit(t, gitrelations.Config{
			RootID: "r1", RootDir: repoDir, MaxCommitFilesWork: 2,
		}, "SELECT f.path FROM git_commits c CROSS JOIN git_commit_files f ON f.sha = c.sha", "git_commit_files", nil, nil)

		// Single large commit: MaxCommitFileRows suggests path (and succeeds),
		// while MaxOutputBytes on Git's diff output suggests nothing.
		largeDir := t.TempDir()
		runGitFixture(t, largeDir, "init")
		for i := range 20 {
			writeFixtureFile(t, filepath.Join(largeDir, fmt.Sprintf("long_filename_%02d.txt", i)), []byte("body\n"))
		}
		runGitFixture(t, largeDir, "add", ".")
		runGitFixture(t, largeDir, "commit", "-m", "many files")
		largeSHA := runGitFixture(t, largeDir, "rev-parse", "HEAD")

		assertGitWorkLimit(t, gitrelations.Config{
			RootID: "r1", RootDir: largeDir, MaxCommitFileRows: 3,
		}, "SELECT path FROM git_commit_files WHERE sha = '"+largeSHA+"'", "git_commit_files", []string{"path"}, map[string]string{
			"path": "long_filename_01.txt",
		})

		assertGitWorkLimit(t, gitrelations.Config{
			RootID: "r1", RootDir: largeDir, MaxOutputBytes: 120,
		}, "SELECT path FROM git_commit_files WHERE sha = '"+largeSHA+"'", "git_commit_files", nil, nil)

		assertGitWorkLimit(t, gitrelations.Config{
			RootID: "r1", RootDir: largeDir, MaxOutputBytes: 120,
		}, "SELECT path FROM git_commit_files", "git_commit_files", nil, nil)
	})
}

func TestWorkLimitAdviceForRefsAndStatus(t *testing.T) {
	t.Run("git_refs_limits", func(t *testing.T) {
		repoDir := t.TempDir()
		runGitFixture(t, repoDir, "init")
		writeFixtureFile(t, filepath.Join(repoDir, "a.txt"), []byte("a\n"))
		runGitFixture(t, repoDir, "add", "a.txt")
		runGitFixture(t, repoDir, "commit", "-m", "init")
		for i := range 6 {
			runGitFixture(t, repoDir, "branch", fmt.Sprintf("branch-name-%02d", i))
		}

		// MaxRefs -> name succeeds.
		assertGitWorkLimit(t, gitrelations.Config{
			RootID: "r1", RootDir: repoDir, MaxRefs: 2,
		}, "SELECT name FROM git_refs", "git_refs", []string{"name"}, map[string]string{
			"name": "refs/heads/branch-name-01",
		})

		// MaxOutputBytes on for-each-ref -> name succeeds.
		assertGitWorkLimit(t, gitrelations.Config{
			RootID: "r1", RootDir: repoDir, MaxOutputBytes: 180,
		}, "SELECT name FROM git_refs", "git_refs", []string{"name"}, map[string]string{
			"name": "refs/heads/branch-name-01",
		})

		// Detached HEAD synthetic row hitting MaxRefs -> name = 'HEAD' succeeds.
		sha := runGitFixture(t, repoDir, "rev-parse", "HEAD")
		runGitFixture(t, repoDir, "checkout", "--detach", sha)
		assertGitWorkLimit(t, gitrelations.Config{
			RootID: "r1", RootDir: repoDir, MaxRefs: 7,
		}, "SELECT name FROM git_refs", "git_refs", []string{"name"}, map[string]string{
			"name": "HEAD",
		})
	})

	t.Run("git_status_limits", func(t *testing.T) {
		repoDir := t.TempDir()
		runGitFixture(t, repoDir, "init")
		writeFixtureFile(t, filepath.Join(repoDir, "base.txt"), []byte("base\n"))
		runGitFixture(t, repoDir, "add", "base.txt")
		runGitFixture(t, repoDir, "commit", "-m", "base")
		for i := range 15 {
			writeFixtureFile(t, filepath.Join(repoDir, fmt.Sprintf("dirty_status_file_%02d.txt", i)), []byte("dirty\n"))
		}

		// MaxStatusEntries on working tree entries -> path succeeds.
		assertGitWorkLimit(t, gitrelations.Config{
			RootID: "r1", RootDir: repoDir, MaxStatusEntries: 2,
		}, "SELECT path FROM git_status", "git_status", []string{"path"}, map[string]string{
			"path": "dirty_status_file_01.txt",
		})

		// MaxStatusEntries on editor drafts -> path succeeds.
		draftDir := t.TempDir()
		runGitFixture(t, draftDir, "init")
		writeFixtureFile(t, filepath.Join(draftDir, "base.txt"), []byte("base\n"))
		runGitFixture(t, draftDir, "add", "base.txt")
		runGitFixture(t, draftDir, "commit", "-m", "base")
		assertGitWorkLimit(t, gitrelations.Config{
			RootID: "r1", RootDir: draftDir, MaxStatusEntries: 2,
			DraftPaths: func(context.Context) (map[string]bool, error) {
				return map[string]bool{"d1.txt": true, "d2.txt": true, "d3.txt": true}, nil
			},
		}, "SELECT path FROM git_status", "git_status", []string{"path"}, map[string]string{
			"path": "d1.txt",
		})

		// MaxOutputBytes on git status output -> no filter helps.
		assertGitWorkLimit(t, gitrelations.Config{
			RootID: "r1", RootDir: repoDir, MaxOutputBytes: 120,
		}, "SELECT path FROM git_status", "git_status", nil, nil)
	})
}

// A join answers from one tip and spends one budget, however many reads SQLite
// turns it into. The next statement starts again.
func TestJoinedStatementSharesTipAndBudget(t *testing.T) {
	repoDir := t.TempDir()
	runGitFixture(t, repoDir, "init")
	for i := range 3 {
		writeFixtureFile(t, filepath.Join(repoDir, "a.txt"), fmt.Appendf(nil, "%d\n", i))
		runGitFixture(t, repoDir, "add", "a.txt")
		runGitFixture(t, repoDir, "commit", "-m", fmt.Sprintf("commit %d", i))
	}
	run := func(limit int) (views int, out string, err error) {
		readers := &recordrelations.Readers{}
		gitrelations.NewReader(gitrelations.Config{
			RootID: "r1", RootDir: repoDir, MaxCommitFilesWork: limit,
			RunGit: func(ctx context.Context, dir string, args []string, dst io.Writer) (int, error) {
				if args[0] == "rev-parse" {
					views++
				}
				raw, code, err := gitexec.Run(ctx, dir, args, gitexec.Opts{Profile: gitexec.ProfileHermetic})
				if err == nil {
					_, err = dst.Write(raw)
				}
				return code, err
			},
		}).Bind(readers)
		join := "SELECT count(*) FROM git_commits c CROSS JOIN git_commit_files f ON f.sha = c.sha;"
		var stdout bytes.Buffer
		_, err = shell.Run(t.Context(), shell.Invocation{
			Args: []string{"-readonly", "root.db", join + join}, Stdout: &stdout, Stderr: io.Discard,
			Broker: &testRootBroker{roots: map[string]*testRootEntry{"root.db": {rootID: "r1", readers: readers}}}, Budget: testBudget{},
		})
		return views, strings.Join(strings.Fields(stdout.String()), " "), err
	}
	views, out, err := run(3)
	testutil.FailErr(t, "join within budget", err)
	if out != "3 3" || views != 2 {
		t.Fatalf("rows %q from %d tips, want 3 from one tip in each statement", out, views)
	}
	if _, _, err := run(2); shell.Kind(err) != shell.BudgetExceeded {
		t.Fatalf("join past the budget = %v, want %q", err, shell.BudgetExceeded)
	}
}

// A tracked path this host cannot name is counted as missing, not dropped.
func TestUnnameablePathIsReported(t *testing.T) {
	repoDir := t.TempDir()
	runGitFixture(t, repoDir, "init")
	blob := runGitFixture(t, repoDir, "hash-object", "-w", "--stdin")
	runGitFixture(t, repoDir, "update-index", "--add", "--cacheinfo", "100644,"+blob+`,odd\name.txt`)
	runGitFixture(t, repoDir, "update-index", "--add", "--cacheinfo", "100644,"+blob+",plain.txt")
	runGitFixture(t, repoDir, "commit", "-m", "odd name")
	reader := gitrelations.NewReader(gitrelations.Config{RootID: "r1", RootDir: repoDir})
	want := []recordrelations.Incomplete{{Reason: recordrelations.ReasonLedgerUnavailable, Subject: "r1", Count: 1}}
	files, gaps, err := reader.CommitFiles(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "commit files", err)
	if len(files) != 1 || files[0].Path != "plain.txt" || !slices.Equal(gaps, want) {
		t.Fatalf("files = %+v gaps = %+v", files, gaps)
	}
	status, gaps, err := reader.Status(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "status", err)
	if len(status) != 1 || status[0].Path != "plain.txt" || !slices.Equal(gaps, want) {
		t.Fatalf("status = %+v gaps = %+v", status, gaps)
	}
}

func TestCompletenessStatus3AndFramingErrors(t *testing.T) {
	t.Run("shallow_clone_returns_status_3_with_coverage_row_through_sql", func(t *testing.T) {
		originDir := t.TempDir()
		runGitFixture(t, originDir, "init")
		writeFixtureFile(t, filepath.Join(originDir, "f.txt"), []byte("1\n"))
		runGitFixture(t, originDir, "add", "f.txt")
		runGitFixture(t, originDir, "commit", "-m", "first")
		writeFixtureFile(t, filepath.Join(originDir, "f.txt"), []byte("2\n"))
		runGitFixture(t, originDir, "add", "f.txt")
		runGitFixture(t, originDir, "commit", "-m", "second")

		shallowDir := filepath.Join(t.TempDir(), "shallow")
		runGitFixture(t, filepath.Dir(shallowDir), "clone", "--depth=1", "file://"+originDir, shallowDir)

		shallowReaders, fullReaders := &recordrelations.Readers{}, &recordrelations.Readers{}
		gitrelations.NewReader(gitrelations.Config{RootID: "root-shallow", RootDir: shallowDir}).Bind(shallowReaders)
		gitrelations.NewReader(gitrelations.Config{RootID: "root-full", RootDir: originDir}).Bind(fullReaders)

		broker := &testRootBroker{
			roots: map[string]*testRootEntry{
				"shallow.db": {rootID: "root-shallow", readers: shallowReaders},
				"full.db":    {rootID: "root-full", readers: fullReaders},
				"records.db": {rootID: "records", readers: &recordrelations.Readers{}, records: true},
			},
		}

		// Shallow clone through SQL returns status 3 and populates records.coverage.
		var stdout, stderr bytes.Buffer
		res, err := shell.Run(t.Context(), shell.Invocation{
			Args:   []string{"-readonly", "shallow.db", "ATTACH 'records.db' AS records; SELECT sha FROM git_commits; SELECT relation, reason, subject, count FROM records.coverage"},
			Stdout: &stdout,
			Stderr: &stderr,
			Broker: broker,
			Budget: testBudget{},
		})
		testutil.FailErr(t, "shallow sql query", err)
		if res.Status != 3 || !res.IncompleteEvidence {
			t.Fatalf("shallow query status=%d incomplete=%t stderr=%q, want status=3 incomplete=true", res.Status, res.IncompleteEvidence, stderr.String())
		}
		if !strings.Contains(stdout.String(), "git_commits|shallow_history|root-shallow|1") {
			t.Fatalf("expected records.coverage shallow_history row, got stdout=%q", stdout.String())
		}

		// Control: full clone returns status 0 and no coverage row.
		stdout.Reset()
		stderr.Reset()
		res, err = shell.Run(t.Context(), shell.Invocation{
			Args:   []string{"-readonly", "full.db", "SELECT sha FROM git_commits"},
			Stdout: &stdout,
			Stderr: &stderr,
			Broker: broker,
			Budget: testBudget{},
		})
		testutil.FailErr(t, "full clone sql control", err)
		if res.Status != 0 || res.IncompleteEvidence || len(res.Coverage) != 0 {
			t.Fatalf("full clone control status=%d incomplete=%t cov=%+v", res.Status, res.IncompleteEvidence, res.Coverage)
		}
	})

	t.Run("unreadable_shallow_marker_is_a_gap", func(t *testing.T) {
		repoDir := t.TempDir()
		runGitFixture(t, repoDir, "init")
		writeFixtureFile(t, filepath.Join(repoDir, "f.txt"), []byte("1\n"))
		runGitFixture(t, repoDir, "add", "f.txt")
		runGitFixture(t, repoDir, "commit", "-m", "first")
		// A link to itself cannot be read, and it is not absent either.
		testutil.FailErr(t, "link marker to itself", os.Symlink("shallow", filepath.Join(repoDir, ".git", "shallow")))

		_, gaps, err := gitrelations.NewReader(gitrelations.Config{RootID: "root-unread", RootDir: repoDir}).Commits(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "commits beside an unreadable marker", err)
		if len(gaps) != 1 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable || gaps[0].Subject != "root-unread" {
			t.Fatalf("unreadable marker gaps = %+v, want one ledger_unavailable", gaps)
		}
	})

	t.Run("cancellation_and_malformed_output_preserved", func(t *testing.T) {
		repoDir := t.TempDir()
		runGitFixture(t, repoDir, "init")
		writeFixtureFile(t, filepath.Join(repoDir, "a.txt"), []byte("a\n"))
		runGitFixture(t, repoDir, "add", "a.txt")
		runGitFixture(t, repoDir, "commit", "-m", "one")

		// Pre-canceled context returns context.Canceled, never empty complete data.
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		r := gitrelations.NewReader(gitrelations.Config{RootID: "r-cancel", RootDir: repoDir})
		if _, _, err := r.Commits(canceledCtx, recordrelations.Request{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Commits err = %v, want context.Canceled", err)
		}

		// Malformed truncated git log output (missing trailing NUL) reports ReasonLedgerUnavailable.
		malformed := gitrelations.NewReader(gitrelations.Config{
			RootID:  "r-malformed",
			RootDir: repoDir,
			RunGit: func(_ context.Context, _ string, args []string, dst io.Writer) (int, error) {
				if len(args) > 0 && args[0] == "rev-parse" {
					_, _ = dst.Write([]byte("0123456789abcdef0123456789abcdef01234567\n"))
					return 0, nil
				}
				if len(args) > 0 && args[0] == "symbolic-ref" {
					_, _ = dst.Write([]byte("refs/heads/main\n"))
					return 0, nil
				}
				_, _ = dst.Write([]byte("0123456789abcdef0123456789abcdef01234567\x00truncated"))
				return 0, nil
			},
		})
		_, gaps, err := malformed.Commits(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "malformed commits", err)
		if len(gaps) == 0 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
			t.Fatalf("malformed output gaps = %+v, want ReasonLedgerUnavailable", gaps)
		}
	})
}

func TestZeroGitWorkAndTwoRootIsolation(t *testing.T) {
	t.Run("query_without_git_relation_does_zero_git_work", func(t *testing.T) {
		repoDir := t.TempDir()
		runGitFixture(t, repoDir, "init")
		writeFixtureFile(t, filepath.Join(repoDir, "a.txt"), []byte("a\n"))
		runGitFixture(t, repoDir, "add", "a.txt")
		runGitFixture(t, repoDir, "commit", "-m", "init")

		var calls atomic.Int32
		gitReader := gitrelations.NewReader(gitrelations.Config{
			RootID:  "root-a",
			RootDir: repoDir,
			RunGit: func(ctx context.Context, dir string, args []string, dst io.Writer) (int, error) {
				calls.Add(1)
				_, code, err := gitexec.RunTo(ctx, dir, args, gitexec.Opts{Profile: gitexec.ProfileHermetic, Offline: true}, dst)
				return code, err
			},
		})
		readers := &recordrelations.Readers{}
		gitReader.Bind(readers)

		broker := &testRootBroker{
			roots: map[string]*testRootEntry{"root.db": {rootID: "root-a", readers: readers}},
		}
		var stdout, stderr bytes.Buffer
		res, err := shell.Run(t.Context(), shell.Invocation{
			Args:   []string{"-readonly", "root.db", "SELECT 1"},
			Stdout: &stdout,
			Stderr: &stderr,
			Broker: broker,
			Budget: testBudget{},
		})
		testutil.FailErr(t, "non-git query", err)
		if res.Status != 0 || calls.Load() != 0 {
			t.Fatalf("non-git query status=%d gitCalls=%d, want 0/0", res.Status, calls.Load())
		}

		// Control: querying git_commits runs Git work and marks untrusted when subject is read.
		stdout.Reset()
		res, err = shell.Run(t.Context(), shell.Invocation{
			Args:   []string{"-readonly", "root.db", "SELECT sha, subject FROM git_commits"},
			Stdout: &stdout,
			Stderr: &stderr,
			Broker: broker,
			Budget: testBudget{},
		})
		testutil.FailErr(t, "git query control", err)
		if res.Status != 0 || calls.Load() == 0 || !res.Untrusted {
			t.Fatalf("git query control status=%d gitCalls=%d untrusted=%t", res.Status, calls.Load(), res.Untrusted)
		}
		// Reading sha without subject must NOT mark untrusted.
		stdout.Reset()
		res, err = shell.Run(t.Context(), shell.Invocation{
			Args:   []string{"-readonly", "root.db", "SELECT sha FROM git_commits"},
			Stdout: &stdout,
			Stderr: &stderr,
			Broker: broker,
			Budget: testBudget{},
		})
		testutil.FailErr(t, "git sha-only query", err)
		if res.Status != 0 || res.Untrusted {
			t.Fatalf("sha-only query status=%d untrusted=%t, want 0/false", res.Status, res.Untrusted)
		}
	})

	t.Run("two_roots_identical_path_isolation_and_control", func(t *testing.T) {
		dirA := t.TempDir()
		runGitFixture(t, dirA, "init")
		writeFixtureFile(t, filepath.Join(dirA, "shared.txt"), []byte("from A\n"))
		runGitFixture(t, dirA, "add", "shared.txt")
		runGitFixture(t, dirA, "commit", "-m", "commit A")
		shaA := runGitFixture(t, dirA, "rev-parse", "HEAD")

		dirB := t.TempDir()
		runGitFixture(t, dirB, "init")
		writeFixtureFile(t, filepath.Join(dirB, "shared.txt"), []byte("from B\n"))
		runGitFixture(t, dirB, "add", "shared.txt")
		runGitFixture(t, dirB, "commit", "-m", "commit B")
		shaB := runGitFixture(t, dirB, "rev-parse", "HEAD")

		readersA, readersB := &recordrelations.Readers{}, &recordrelations.Readers{}
		gitrelations.NewReader(gitrelations.Config{RootID: "root-a", RootDir: dirA}).Bind(readersA)
		gitrelations.NewReader(gitrelations.Config{RootID: "root-b", RootDir: dirB}).Bind(readersB)

		broker := &testRootBroker{
			roots: map[string]*testRootEntry{
				"a.db": {rootID: "root-a", readers: readersA},
				"b.db": {rootID: "root-b", readers: readersB},
			},
		}

		var stdout, stderr bytes.Buffer
		res, err := shell.Run(t.Context(), shell.Invocation{
			Args: []string{"-readonly", "a.db",
				"ATTACH 'b.db' AS b; " +
					"SELECT a.root_id, a.sha, b.root_id, b.sha FROM main.git_commit_files a " +
					"JOIN b.git_commit_files b ON a.root_id = b.root_id AND a.path = b.path"},
			Stdout: &stdout,
			Stderr: &stderr,
			Broker: broker,
			Budget: testBudget{},
		})
		testutil.FailErr(t, "root-isolated join", err)
		if res.Status != 0 || strings.TrimSpace(stdout.String()) != "" {
			t.Fatalf("root-isolated join produced cross-root rows: status=%d out=%q", res.Status, stdout.String())
		}

		// Control: dropping root_id from the join attributes root-a's commit to root-b's path.
		stdout.Reset()
		res, err = shell.Run(t.Context(), shell.Invocation{
			Args: []string{"-readonly", "a.db",
				"ATTACH 'b.db' AS b; " +
					"SELECT a.root_id, a.sha, b.root_id, b.sha FROM main.git_commit_files a " +
					"JOIN b.git_commit_files b ON a.path = b.path"},
			Stdout: &stdout,
			Stderr: &stderr,
			Broker: broker,
			Budget: testBudget{},
		})
		testutil.FailErr(t, "control drop root_id join", err)
		wantControl := "root-a|" + shaA + "|root-b|" + shaB + "\n"
		if res.Status != 0 || stdout.String() != wantControl {
			t.Fatalf("control join got %q, want %q", stdout.String(), wantControl)
		}
	})
}

type testRootEntry struct {
	rootID  string
	readers *recordrelations.Readers
	records bool
}

type testRootBroker struct {
	roots map[string]*testRootEntry
}

func (b *testRootBroker) Open(_ context.Context, operand string, _ bool) (*shell.Lease, error) {
	entry, ok := b.roots[operand]
	if !ok {
		return nil, shell.ErrUnknownName
	}
	lease := &shell.Lease{
		RootID:        entry.rootID,
		ReadOnly:      true,
		New:           true,
		Memory:        true,
		Records:       entry.records,
		RecordReaders: entry.readers,
		Validate:      func(context.Context) error { return nil },
		Authorize:     func(context.Context, string) error { return nil },
		Close:         func() error { return nil },
	}
	if !entry.records {
		lease.Source = testStaticSource{rootID: entry.rootID}
	}
	return lease, nil
}

func (b *testRootBroker) Guard(_ context.Context, _ []string, publish func() error) error {
	return publish()
}

type testStaticSource struct {
	rootID string
}

func (s testStaticSource) Load(_ context.Context, _ []string) (relation.Snapshot, error) {
	return relation.Snapshot{
		ID: "snap-" + s.rootID,
		Tables: map[string][][]any{
			"snapshot": {{int64(relation.SchemaVersion), "snap-" + s.rootID, s.rootID, nil, int64(0)}},
		},
	}, nil
}

func (s testStaticSource) EditCapabilities(context.Context) ([][]any, error) { return nil, nil }

type testBudget struct{}

func (testBudget) Reserve(context.Context, string, int64) (func(), error) {
	return func() {}, nil
}
