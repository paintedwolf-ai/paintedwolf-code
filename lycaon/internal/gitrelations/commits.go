package gitrelations

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// NUL-delimited 5-field commit format used with `git log -z`.
// Git commit headers and subjects cannot contain NUL bytes, so every commit
// produces exactly 5 NUL-terminated tokens even when subject holds 0x1e,
// newlines, or arbitrary UTF-8.
const (
	commitLogFormat = "%H%x00%aI%x00%cI%x00%P%x00%s"
	commitFields    = 5
)

// Commits reads git_commits for the actor's branch view.
func (r *Reader) Commits(ctx context.Context, req recordrelations.Request) ([]recordrelations.GitCommitsRow, []recordrelations.Incomplete, error) {
	ctx = scoped(ctx)
	if !r.matchesRootFilter(req) {
		return nil, nil, nil
	}
	if r.cfg.ViewUnavailable {
		return nil, []recordrelations.Incomplete{r.gap(recordrelations.ReasonLedgerUnavailable)}, nil
	}
	state, repo, _ := r.discover()
	if state == gitstate.RepoAbsent {
		return nil, nil, nil
	}
	gaps := r.shallowGaps(state, repo)
	if state == gitstate.RepoUnreadable {
		return nil, gaps, nil
	}

	view, err := r.resolveView(ctx, state, repo)
	if err != nil {
		return nil, nil, err
	}
	if view.unreadable {
		gaps = append(gaps, recordrelations.Incomplete{
			Reason:  recordrelations.ReasonLedgerUnavailable,
			Subject: r.cfg.RootID,
			Count:   1,
		})
		return nil, gaps, nil
	}
	if view.unborn || view.tipSHA == "" {
		return nil, gaps, nil
	}

	if shaVal, hasSHA := req.Equal["sha"]; hasSHA {
		sha, ok := shaVal.(string)
		if !ok || len(sha) != len(view.tipSHA) || !isCanonicalHex(sha) {
			return nil, gaps, nil
		}
		if err := r.chargeCommit(ctx); err != nil {
			return nil, nil, err
		}
		reachable, unreadable, err := r.isReachableFrom(ctx, repo.Root, sha, view.tipSHA)
		if err != nil {
			return nil, nil, err
		}
		if unreadable {
			gaps = append(gaps, recordrelations.Incomplete{
				Reason:  recordrelations.ReasonLedgerUnavailable,
				Subject: sha,
				Count:   1,
			})
			return nil, gaps, nil
		}
		if !reachable {
			return nil, gaps, nil
		}
		out, code, err := r.runBounded(ctx, repo.Root, commitLogArgs(1, "--no-walk=unsorted", sha))
		if err != nil {
			if isFatalError(ctx, err) {
				return nil, nil, err
			}
			gaps = append(gaps, recordrelations.Incomplete{
				Reason:  recordrelations.ReasonLedgerUnavailable,
				Subject: sha,
				Count:   1,
			})
			return nil, gaps, nil
		}
		if code != 0 {
			gaps = append(gaps, recordrelations.Incomplete{
				Reason:  recordrelations.ReasonLedgerUnavailable,
				Subject: sha,
				Count:   1,
			})
			return nil, gaps, nil
		}
		rows, malformed := parseCommitLogZ(r.cfg.RootID, out)
		if malformed {
			gaps = append(gaps, recordrelations.Incomplete{
				Reason:  recordrelations.ReasonLedgerUnavailable,
				Subject: sha,
				Count:   1,
			})
		}
		return rows, gaps, nil
	}

	var rows []recordrelations.GitCommitsRow
	var stopped []recordrelations.Incomplete
	if n, dated, ok := r.newestWanted(req); ok {
		rows, stopped, err = r.newestCommits(ctx, repo.Root, view.tipSHA, n, dated)
	} else {
		rows, stopped, err = r.logCommits(ctx, repo.Root, r.cfg.MaxCommits, view.tipSHA)
	}
	if err != nil {
		return nil, nil, err
	}
	return rows, append(gaps, stopped...), nil
}

// newestWanted reports how many of the newest commits answer the statement,
// and whether it orders them by time.
func (r *Reader) newestWanted(req recordrelations.Request) (n int, dated, ok bool) {
	if req.First == nil || req.First.Count > int64(r.cfg.MaxCommits) {
		return 0, false, false
	}
	for column := range req.Equal {
		if column != "root_id" {
			return 0, false, false
		}
	}
	if len(req.First.By) == 0 {
		return int(req.First.Count), false, true
	}
	by := req.First.By[0]
	return int(req.First.Count), true, by.Column == "commit_time" && by.Desc
}

// newestCommits returns every commit that can be among the n newest. Git walks
// from children to parents, so a parent dated after its child comes late. When
// n commits are dated floor or later, the n newest are too, and Git selects
// all of those.
func (r *Reader) newestCommits(ctx context.Context, repoRoot, tip string, n int, dated bool) ([]recordrelations.GitCommitsRow, []recordrelations.Incomplete, error) {
	if n == 0 {
		return nil, nil, nil
	}
	head, gaps, err := r.logCommits(ctx, repoRoot, n, tip)
	if err != nil {
		return nil, nil, err
	}
	// logCommits reports a stop at n commits, which here is the request.
	whole := len(gaps) == 0
	if !whole && len(head) < n {
		return head, gaps, nil
	}
	if whole || !dated {
		return head, nil, nil
	}
	floor := int64(math.MaxInt64)
	for _, row := range head {
		at, err := time.Parse(time.RFC3339, row.CommitTime)
		if err != nil {
			return head, []recordrelations.Incomplete{r.gap(recordrelations.ReasonLedgerUnavailable)}, nil //nolint:nilerr // The answer states the gap.
		}
		floor = min(floor, at.Unix())
	}
	rows, gaps, err := r.logCommits(ctx, repoRoot, r.cfg.MaxCommits, "--since-as-filter=@"+strconv.FormatInt(floor, 10)+" +0000", tip)
	if err != nil {
		return nil, nil, err
	}
	if len(gaps) > 0 {
		return head, gaps, nil
	}
	return rows, nil, nil
}

func (r *Reader) gap(reason recordrelations.IncompleteReason) recordrelations.Incomplete {
	return recordrelations.Incomplete{Reason: reason, Subject: r.cfg.RootID, Count: 1}
}

func commitLogArgs(limit int, selection ...string) []string {
	args := []string{"log", "-z", "-n", strconv.Itoa(limit), "--encoding=UTF-8", "--format=" + commitLogFormat}
	return append(append(args, selection...), "--")
}

// logCommits reads at most limit commits in Git's order. Commits left out by a
// limit are reported, and those read before it are returned.
func (r *Reader) logCommits(ctx context.Context, repoRoot string, limit int, selection ...string) ([]recordrelations.GitCommitsRow, []recordrelations.Incomplete, error) {
	out, code, err := r.runPrefix(ctx, repoRoot, commitLogArgs(limit+1, selection...))
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	stopped := errors.Is(err, ErrWorkBudget) || errors.Is(err, context.DeadlineExceeded)
	if stopped {
		out = completeCommits(out)
	} else if err != nil || code != 0 {
		return nil, []recordrelations.Incomplete{r.gap(recordrelations.ReasonLedgerUnavailable)}, nil //nolint:nilerr // The answer states the gap.
	}
	rows, malformed := parseCommitLogZ(r.cfg.RootID, out)
	var gaps []recordrelations.Incomplete
	if malformed {
		gaps = append(gaps, r.gap(recordrelations.ReasonLedgerUnavailable))
	}
	if len(rows) > limit {
		rows, stopped = rows[:limit], true
	}
	if stopped {
		gaps = append(gaps, r.gap(recordrelations.ReasonBudget))
	}
	return rows, gaps, nil
}

// completeCommits drops a commit that the output ends in the middle of.
func completeCommits(raw []byte) []byte {
	tokens, end := 0, 0
	for i, c := range raw {
		if c != 0 {
			continue
		}
		if tokens++; tokens%commitFields == 0 {
			end = i + 1
		}
	}
	return raw[:end]
}

// utcTime spells a commit's time in UTC, so that the order of the text is the
// order of time.
func utcTime(stamp string) string {
	at, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		return stamp
	}
	return at.UTC().Format(time.RFC3339)
}

// parseCommitLogZ parses `git log -z --format=%H%x00%aI%x00%cI%x00%P%x00%s`.
// With -z, Git terminates every commit record with NUL, so N commits produce a
// trailing NUL and 5*N NUL-separated tokens before it.
func parseCommitLogZ(rootID string, raw []byte) ([]recordrelations.GitCommitsRow, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	if raw[len(raw)-1] != 0 {
		return nil, true
	}
	tokens := bytes.Split(raw[:len(raw)-1], []byte{0})
	if len(tokens)%commitFields != 0 {
		return nil, true
	}
	rows := make([]recordrelations.GitCommitsRow, 0, len(tokens)/commitFields)
	for i := 0; i < len(tokens); i += commitFields {
		sha := string(tokens[i])
		if !isCanonicalHex(sha) {
			return rows, true
		}
		authorTime := utcTime(string(tokens[i+1]))
		commitTime := utcTime(string(tokens[i+2]))
		parents := strings.Fields(string(tokens[i+3]))
		subject := string(tokens[i+4])
		var firstParent *string
		if len(parents) > 0 {
			p := parents[0]
			firstParent = &p
		}
		rows = append(rows, recordrelations.GitCommitsRow{
			RootId:       rootID,
			Sha:          sha,
			AuthorTime:   authorTime,
			CommitTime:   commitTime,
			Subject:      subject,
			ParentCount:  int64(len(parents)),
			FirstParent:  firstParent,
			RowUntrusted: true,
		})
	}
	return rows, false
}
