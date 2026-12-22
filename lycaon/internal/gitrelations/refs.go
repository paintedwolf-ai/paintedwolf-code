package gitrelations

import (
	"bytes"
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// Refs reads git_refs for the root's repository, including branches, remotes,
// tags, and a synthetic HEAD row when HEAD is detached.
func (r *Reader) Refs(ctx context.Context, req recordrelations.Request) ([]recordrelations.GitRefsRow, []Gap, error) {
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

	out, code, err := r.cfg.RunGit(ctx, repo.Root, []string{
		"for-each-ref", "--format=%(refname)%00%(objectname)%00%(HEAD)",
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

	var rows []recordrelations.GitRefsRow
	for _, line := range bytes.Split(out, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		fields := bytes.SplitN(line, []byte{0}, 3)
		if len(fields) < 3 {
			continue
		}
		name := string(fields[0])
		sha := string(fields[1])
		kind, ok := refKind(name)
		if !ok {
			continue
		}
		var isHead int64
		if strings.TrimSpace(string(fields[2])) == "*" {
			isHead = 1
		}
		rows = append(rows, recordrelations.GitRefsRow{
			RootId: r.cfg.RootID,
			Name:   name,
			Kind:   kind,
			Sha:    sha,
			IsHead: isHead,
		})
	}

	head := r.observeState(ctx, state, repo)
	if head.HeadCommit != "" && head.HeadRef == "" {
		rows = append(rows, recordrelations.GitRefsRow{
			RootId: r.cfg.RootID,
			Name:   "HEAD",
			Kind:   "head",
			Sha:    head.HeadCommit,
			IsHead: 1,
		})
	}
	return rows, gaps, nil
}

func refKind(name string) (string, bool) {
	switch {
	case strings.HasPrefix(name, "refs/heads/"):
		return "branch", true
	case strings.HasPrefix(name, "refs/remotes/"):
		return "remote", true
	case strings.HasPrefix(name, "refs/tags/"):
		return "tag", true
	default:
		return "", false
	}
}
