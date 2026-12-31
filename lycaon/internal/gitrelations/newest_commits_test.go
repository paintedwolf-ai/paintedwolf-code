package gitrelations_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// importHistory writes one line of commits, the oldest first, each made at its
// time and written in its time zone.
func importHistory(t *testing.T, times []time.Time) string {
	t.Helper()
	repo := t.TempDir()
	runGitFixture(t, repo, "init")
	var in bytes.Buffer
	for i, at := range times {
		subject := fmt.Sprintf("change %d", i)
		fmt.Fprintf(&in, "commit refs/heads/main\ncommitter A <a@example.com> %d %s\ndata %d\n%s\n", at.Unix(), at.Format("-0700"), len(subject), subject)
	}
	in.WriteString("done\n")
	out, code, err := gitexec.Run(t.Context(), repo, []string{"fast-import", "--quiet", "--done"}, gitexec.Opts{Profile: gitexec.ProfileHermetic, Input: in.Bytes(), Timeout: time.Minute})
	testutil.FailErr(t, "import history", err)
	if code != 0 {
		t.Fatalf("import history exited %d: %s", code, out)
	}
	return repo
}

func hourly(n int) []time.Time {
	start := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	out := make([]time.Time, n)
	for i := range out {
		out[i] = start.Add(time.Duration(i) * time.Hour)
	}
	return out
}

func queryCommits(t *testing.T, cfg gitrelations.Config, query string) (shell.Result, []string) {
	t.Helper()
	cfg.RootID = "r"
	readers := &recordrelations.Readers{}
	gitrelations.NewReader(cfg).Bind(readers)
	var stdout, stderr bytes.Buffer
	res, err := shell.Run(t.Context(), shell.Invocation{
		Args: []string{"-readonly", "root.db", query}, Stdout: &stdout, Stderr: &stderr,
		Broker: &testRootBroker{roots: map[string]*testRootEntry{"root.db": {rootID: "r", readers: readers}}},
		Budget: testBudget{},
	})
	testutil.FailErr(t, query+": "+stderr.String(), err)
	return res, strings.Split(strings.TrimSpace(stdout.String()), "\n")
}

func onlyBudget(coverage []recordrelations.CoverageEntry) bool {
	return len(coverage) > 0 && !slices.ContainsFunc(coverage, func(e recordrelations.CoverageEntry) bool {
		return e.Reason != recordrelations.ReasonBudget
	})
}

// A clock that was wrong when a commit was made puts a parent after its child.
// The newest rows are the same with and without a limit.
func TestNewestCommitsAgreeWithTheWholeHistory(t *testing.T) {
	times := hourly(60)
	times[4] = times[57].Add(time.Minute)
	times[9] = times[59].Add(24 * time.Hour)
	times[30] = times[0]
	// An hour later on the clock, and earlier in time.
	times[58] = times[56].Add(30 * time.Minute).In(time.FixedZone("", 5*3600))
	cfg := gitrelations.Config{RootDir: importHistory(t, times)}
	res, whole := queryCommits(t, cfg, "SELECT subject, commit_time FROM git_commits ORDER BY commit_time DESC, sha")
	if res.Status != 0 || len(res.Coverage) != 0 {
		t.Fatalf("whole history: status %d, coverage %+v", res.Status, res.Coverage)
	}
	if !strings.HasPrefix(whole[0], "change 9|") {
		t.Fatalf("newest commit = %q", whole[0])
	}
	for _, n := range []int{1, 2, 3, 5, 59, 60, 61} {
		res, got := queryCommits(t, cfg, fmt.Sprintf("SELECT subject, commit_time FROM git_commits ORDER BY commit_time DESC, sha LIMIT %d", n))
		if res.Status != 0 || len(res.Coverage) != 0 {
			t.Fatalf("newest %d: status %d, coverage %+v", n, res.Status, res.Coverage)
		}
		if want := whole[:min(n, len(whole))]; !slices.Equal(got, want) {
			t.Fatalf("newest %d = %v, want %v", n, got, want)
		}
	}
	res, got := queryCommits(t, cfg, "SELECT subject, commit_time FROM git_commits ORDER BY commit_time DESC, sha LIMIT 4 OFFSET 3")
	if res.Status != 0 || len(res.Coverage) != 0 {
		t.Fatalf("commits 4 to 7: status %d, coverage %+v", res.Status, res.Coverage)
	}
	if !slices.Equal(got, whole[3:7]) {
		t.Fatalf("commits 4 to 7 = %v, want %v", got, whole[3:7])
	}
	// Each half of a compound statement is read for the whole statement's limit.
	res, got = queryCommits(t, cfg, "SELECT subject, commit_time FROM git_commits WHERE parent_count = 9 UNION ALL SELECT subject, commit_time FROM git_commits ORDER BY 2 DESC LIMIT 2")
	if res.Status != 0 || len(res.Coverage) != 0 {
		t.Fatalf("compound newest 2: status %d, coverage %+v", res.Status, res.Coverage)
	}
	if !slices.Equal(got, whole[:2]) {
		t.Fatalf("newest 2 of a compound = %v, want %v", got, whole[:2])
	}
}

func TestLongHistoryAnswersFromItsNewestCommits(t *testing.T) {
	const commits = 100_000
	repo := importHistory(t, hourly(commits))
	var read int
	counted := gitrelations.Config{RootDir: repo, RunGit: func(ctx context.Context, dir string, args []string, dst io.Writer) (int, error) {
		_, code, err := gitexec.RunTo(ctx, dir, args, gitexec.Opts{Profile: gitexec.ProfileHermetic, Offline: true, MaxOutput: 32 << 20}, io.MultiWriter(dst, writeCounter{&read}))
		return code, err
	}}
	res, rows := queryCommits(t, counted, "SELECT subject FROM git_commits ORDER BY commit_time DESC LIMIT 3")
	if want := []string{"change 99999", "change 99998", "change 99997"}; res.Status != 0 || !slices.Equal(rows, want) {
		t.Fatalf("status %d, newest commits = %v", res.Status, rows)
	}
	if read > 8<<10 {
		t.Fatalf("read %d bytes of history for three commits", read)
	}

	// A question about the whole history gets its newest part, and is told so.
	res, rows = queryCommits(t, gitrelations.Config{RootDir: repo}, "SELECT count(*), max(commit_time) FROM git_commits")
	newest := hourly(commits)[commits-1].Format(time.RFC3339)
	if want := fmt.Sprintf("%d|%s", gitrelations.DefaultMaxCommits, newest); res.Status != 3 || !onlyBudget(res.Coverage) || rows[0] != want {
		t.Fatalf("status %d, coverage %+v, rows %v, want %s", res.Status, res.Coverage, rows, want)
	}
}

type writeCounter struct{ n *int }

func (w writeCounter) Write(p []byte) (int, error) { *w.n += len(p); return len(p), nil }

// Whatever stops a read, the rows before it are whole commits.
func TestCommitsBeforeALimitAreWhole(t *testing.T) {
	repo := importHistory(t, hourly(40))
	res, all := queryCommits(t, gitrelations.Config{RootDir: repo}, "SELECT sha, subject, commit_time FROM git_commits")
	if res.Status != 0 || len(res.Coverage) != 0 {
		t.Fatalf("all commits: status %d, coverage %+v", res.Status, res.Coverage)
	}
	for _, limit := range []int64{170, 512, 999, 1000, 1001, 4096} {
		res, rows := queryCommits(t, gitrelations.Config{RootDir: repo, MaxOutputBytes: limit}, "SELECT sha, subject, commit_time FROM git_commits")
		if res.Status != 3 || !onlyBudget(res.Coverage) || len(rows) >= len(all) || !slices.Equal(rows, all[:len(rows)]) {
			t.Fatalf("limit %d: status %d, coverage %+v, rows %v", limit, res.Status, res.Coverage, rows)
		}
	}
}

func TestRefsReportsIncompleteWhenCheckedOutBranchMovesBetweenReads(t *testing.T) {
	repo := importHistory(t, hourly(2))

	const joinQuery = "SELECT c.sha FROM git_refs r JOIN git_commits c ON c.sha = r.sha WHERE r.is_head = 1"
	res, rows := queryCommits(t, gitrelations.Config{RootDir: repo}, joinQuery)
	if res.Status != 0 || len(res.Coverage) != 0 || len(rows) != 1 || rows[0] == "" {
		t.Fatalf("steady join: status %d, coverage %+v, rows %v", res.Status, res.Coverage, rows)
	}

	var moved bool
	cfg := gitrelations.Config{
		RootDir: repo,
		RunGit: func(ctx context.Context, dir string, args []string, dst io.Writer) (int, error) {
			if !moved && len(args) > 0 && args[0] == "for-each-ref" {
				moved = true
				runGitFixture(t, repo, "commit", "--allow-empty", "-m", "concurrent advance")
			}
			_, code, err := gitexec.RunTo(ctx, dir, args, gitexec.Opts{Profile: gitexec.ProfileHermetic, Offline: true, MaxOutput: 32 << 20}, dst)
			return code, err
		},
	}
	res, _ = queryCommits(t, cfg, joinQuery)
	if !moved {
		t.Fatal("runner did not intercept for-each-ref")
	}
	hasUnavailable := slices.ContainsFunc(res.Coverage, func(e recordrelations.CoverageEntry) bool {
		return e.Reason == recordrelations.ReasonLedgerUnavailable
	})
	if res.Status != 3 || !hasUnavailable {
		t.Fatalf("moved head join: status %d, coverage %+v, want incomplete with ReasonLedgerUnavailable", res.Status, res.Coverage)
	}
}

func TestViewUnavailableReportsGapBeforeRepoAbsent(t *testing.T) {
	nonRepo := t.TempDir()
	reader := gitrelations.NewReader(gitrelations.Config{
		RootID:          "r",
		RootDir:         nonRepo,
		ViewUnavailable: true,
	})

	commits, gaps, err := reader.Commits(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "Commits with ViewUnavailable", err)
	if len(commits) != 0 || len(gaps) != 1 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable || gaps[0].Subject != "r" {
		t.Fatalf("Commits(ViewUnavailable on non-repo) = %v, gaps=%+v, want ReasonLedgerUnavailable gap", commits, gaps)
	}

	refs, gaps, err := reader.Refs(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "Refs with ViewUnavailable", err)
	if len(refs) != 0 || len(gaps) != 1 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable || gaps[0].Subject != "r" {
		t.Fatalf("Refs(ViewUnavailable on non-repo) = %v, gaps=%+v, want ReasonLedgerUnavailable gap", refs, gaps)
	}
}

func TestCommitsExactFirstParentAndDistinctTimezoneOffsets(t *testing.T) {
	repo := t.TempDir()
	runGitFixture(t, repo, "init")

	authorAt := time.Date(2026, 1, 10, 10, 0, 0, 0, time.FixedZone("", 5*3600+30*60))
	commitAt := time.Date(2026, 1, 10, 11, 0, 0, 0, time.FixedZone("", -4*3600))
	base := commitAt.Add(time.Hour).UTC()

	var in bytes.Buffer
	fmt.Fprintf(&in, "commit refs/heads/main\nmark :1\nauthor A <a@example.com> %d %s\ncommitter C <c@example.com> %d %s\ndata 4\nroot\n",
		authorAt.Unix(), authorAt.Format("-0700"), commitAt.Unix(), commitAt.Format("-0700"))
	fmt.Fprintf(&in, "commit refs/heads/side\nmark :2\ncommitter C <c@example.com> %d +0000\ndata 4\nside\nfrom :1\n", base.Unix())
	fmt.Fprintf(&in, "commit refs/heads/main\nmark :3\ncommitter C <c@example.com> %d +0000\ndata 5\nmain2\nfrom :1\n", base.Add(time.Hour).Unix())
	fmt.Fprintf(&in, "commit refs/heads/main\nmark :4\ncommitter C <c@example.com> %d +0000\ndata 5\nmerge\nfrom :3\nmerge :2\n", base.Add(2*time.Hour).Unix())
	in.WriteString("done\n")

	out, code, err := gitexec.Run(t.Context(), repo, []string{"fast-import", "--quiet", "--done"}, gitexec.Opts{
		Profile: gitexec.ProfileHermetic, Input: in.Bytes(), Timeout: time.Minute,
	})
	testutil.FailErr(t, "fast-import", err)
	if code != 0 {
		t.Fatalf("fast-import exited %d: %s", code, out)
	}

	commits, gaps, err := gitrelations.NewReader(gitrelations.Config{RootID: "r", RootDir: repo}).Commits(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "Commits", err)
	if len(gaps) != 0 || len(commits) != 4 {
		t.Fatalf("commits=%d gaps=%+v, want 4 commits and no gaps", len(commits), gaps)
	}
	bySubject := make(map[string]recordrelations.GitCommitsRow, len(commits))
	for _, c := range commits {
		bySubject[c.Subject] = c
	}

	root := bySubject["root"]
	wantAuthor := authorAt.UTC().Format(time.RFC3339)
	wantCommit := commitAt.UTC().Format(time.RFC3339)
	if root.ParentCount != 0 || root.FirstParent != nil {
		t.Fatalf("root parents = (%d, %v), want (0, nil)", root.ParentCount, root.FirstParent)
	}
	if root.AuthorTime != wantAuthor || root.CommitTime != wantCommit || root.AuthorTime == root.CommitTime {
		t.Fatalf("root times = (author=%q, commit=%q), want (%q, %q)", root.AuthorTime, root.CommitTime, wantAuthor, wantCommit)
	}

	main2 := bySubject["main2"]
	if main2.ParentCount != 1 || main2.FirstParent == nil || *main2.FirstParent != root.Sha {
		t.Fatalf("main2 first parent = %v, want %q", main2.FirstParent, root.Sha)
	}

	side := bySubject["side"]
	merge := bySubject["merge"]
	if merge.ParentCount != 2 || merge.FirstParent == nil || *merge.FirstParent != main2.Sha || *merge.FirstParent == side.Sha {
		t.Fatalf("merge parents = (%d, %v), want (2, %q) distinct from side %q", merge.ParentCount, merge.FirstParent, main2.Sha, side.Sha)
	}
}
