package gitrelations

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

const commitLogFormat = "%H%x00%aI%x00%cI%x00%P%x00%s%x1e"

// Commits reads git_commits for the root's current HEAD view.
func (r *Reader) Commits(ctx context.Context, req recordrelations.Request) ([]recordrelations.GitCommitsRow, []Gap, error) {
	if !r.matchesRootFilter(req) {
		return nil, nil, nil
	}
	state, repo, _ := r.discover()
	if state == gitstate.RepoAbsent {
		return nil, nil, nil
	}
	gaps := r.shallowGaps(ctx, state, repo)
	if state == gitstate.RepoUnreadable {
		return nil, gaps, nil
	}

	if shaVal, hasSHA := req.Equal["sha"]; hasSHA {
		sha, ok := shaVal.(string)
		if !ok || !isSafeObjectID(sha) {
			return nil, gaps, nil
		}
		out, code, err := r.cfg.RunGit(ctx, repo.Root, []string{
			"log", "-n", "1", "--no-walk=unsorted", "--format=" + commitLogFormat, sha, "--",
		})
		if err != nil {
			if isContextError(err) {
				return nil, gaps, err
			}
			gaps = append(gaps, Gap{Reason: ReasonLedgerUnavailable, Subject: sha, Count: 1})
			return nil, gaps, nil
		}
		if code != 0 {
			return nil, gaps, nil
		}
		rows := parseCommitLog(r.cfg.RootID, out)
		return rows, gaps, nil
	}

	head := r.observeState(ctx, state, repo)
	if head.HeadCommit == "" {
		return nil, gaps, nil
	}
	limitArg := fmt.Sprintf("%d", r.cfg.MaxCommits+1)
	out, code, err := r.cfg.RunGit(ctx, repo.Root, []string{
		"log", "-n", limitArg, "--format=" + commitLogFormat, head.HeadCommit, "--",
	})
	if err != nil {
		if isContextError(err) {
			return nil, gaps, err
		}
		gaps = append(gaps, Gap{Reason: ReasonLedgerUnavailable, Subject: r.cfg.RootID, Count: 1})
		return nil, gaps, nil
	}
	if code != 0 {
		gaps = append(gaps, Gap{Reason: ReasonLedgerUnavailable, Subject: r.cfg.RootID, Count: 1})
		return nil, gaps, nil
	}
	rows := parseCommitLog(r.cfg.RootID, out)
	if len(rows) > r.cfg.MaxCommits {
		return nil, gaps, ErrWorkBudget
	}
	return rows, gaps, nil
}

func parseCommitLog(rootID string, raw []byte) []recordrelations.GitCommitsRow {
	if len(raw) == 0 {
		return nil
	}
	records := bytes.Split(raw, []byte{0x1e})
	rows := make([]recordrelations.GitCommitsRow, 0, len(records))
	for _, rec := range records {
		rec = bytes.TrimLeft(rec, "\r\n")
		if len(rec) == 0 {
			continue
		}
		fields := bytes.SplitN(rec, []byte{0}, 5)
		if len(fields) < 5 {
			continue
		}
		sha := string(fields[0])
		authorTime := string(fields[1])
		commitTime := string(fields[2])
		parents := strings.Fields(string(fields[3]))
		subject := string(fields[4])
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
	return rows
}
