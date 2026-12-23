package gitrelations

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// NUL-delimited 5-field commit format used with `git log -z`.
// Git commit headers and subjects cannot contain NUL bytes, so every commit
// produces exactly 5 NUL-terminated tokens even when subject holds 0x1e,
// newlines, or arbitrary UTF-8.
const commitLogFormat = "%H%x00%aI%x00%cI%x00%P%x00%s"

// Commits reads git_commits for the actor's branch view.
func (r *Reader) Commits(ctx context.Context, req recordrelations.Request) ([]recordrelations.GitCommitsRow, []recordrelations.Incomplete, error) {
	ctx = scoped(ctx)
	if !r.matchesRootFilter(req) {
		return nil, nil, nil
	}
	state, repo, _ := r.discover()
	if state == gitstate.RepoAbsent {
		return nil, nil, nil
	}
	gaps, err := r.shallowGaps(ctx, state, repo)
	if err != nil {
		return nil, nil, err
	}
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
		out, code, err := r.runBounded(ctx, repo.Root, []string{
			"log", "-z", "-n", "1", "--no-walk=unsorted", "--format=" + commitLogFormat, sha, "--",
		})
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

	limitArg := fmt.Sprintf("%d", r.cfg.MaxCommits+1)
	out, code, err := r.runBounded(ctx, repo.Root, []string{
		"log", "-z", "-n", limitArg, "--format=" + commitLogFormat, view.tipSHA, "--",
	})
	if err != nil {
		if isFatalError(ctx, err) {
			return nil, nil, err
		}
		gaps = append(gaps, recordrelations.Incomplete{
			Reason:  recordrelations.ReasonLedgerUnavailable,
			Subject: r.cfg.RootID,
			Count:   1,
		})
		return nil, gaps, nil
	}
	if code != 0 {
		gaps = append(gaps, recordrelations.Incomplete{
			Reason:  recordrelations.ReasonLedgerUnavailable,
			Subject: r.cfg.RootID,
			Count:   1,
		})
		return nil, gaps, nil
	}
	rows, malformed := parseCommitLogZ(r.cfg.RootID, out)
	if len(rows) > r.cfg.MaxCommits {
		return nil, nil, ErrWorkBudget
	}
	if malformed {
		gaps = append(gaps, recordrelations.Incomplete{
			Reason:  recordrelations.ReasonLedgerUnavailable,
			Subject: r.cfg.RootID,
			Count:   1,
		})
	}
	return rows, gaps, nil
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
	if len(tokens)%5 != 0 {
		return nil, true
	}
	rows := make([]recordrelations.GitCommitsRow, 0, len(tokens)/5)
	for i := 0; i < len(tokens); i += 5 {
		sha := string(tokens[i])
		if !isCanonicalHex(sha) {
			return rows, true
		}
		authorTime := string(tokens[i+1])
		commitTime := string(tokens[i+2])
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
