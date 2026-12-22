package gitrelations

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// CommitFiles computes git_commit_files lazily per commit. When sha is pinned,
// only that commit is inspected; an unbounded scan stops with ErrWorkBudget
// when commit or row work exceeds the configured budget.
func (r *Reader) CommitFiles(ctx context.Context, req recordrelations.Request) ([]recordrelations.GitCommitFilesRow, []Gap, error) {
	if !r.matchesRootFilter(req) {
		return nil, nil, nil
	}
	state, repo, subPrefix := r.discover()
	if state == gitstate.RepoAbsent {
		return nil, nil, nil
	}
	gaps := r.shallowGaps(ctx, state, repo)
	if state == gitstate.RepoUnreadable {
		return nil, gaps, nil
	}

	var pathFilter string
	hasPathFilter := false
	if pv, ok := req.Equal["path"]; ok {
		s, isStr := pv.(string)
		if !isStr {
			return nil, gaps, nil
		}
		pathFilter = s
		hasPathFilter = true
	}

	if shaVal, hasSHA := req.Equal["sha"]; hasSHA {
		sha, ok := shaVal.(string)
		if !ok || !isSafeObjectID(sha) {
			return nil, gaps, nil
		}
		rows, unreadable, err := r.diffCommitFiles(ctx, repo.Root, subPrefix, sha, pathFilter, hasPathFilter)
		if err != nil {
			return nil, gaps, err
		}
		if unreadable {
			gaps = append(gaps, Gap{Reason: ReasonLedgerUnavailable, Subject: sha, Count: 1})
		}
		return rows, gaps, nil
	}

	head := r.observeState(ctx, state, repo)
	if head.HeadCommit == "" {
		return nil, gaps, nil
	}
	limitArg := fmt.Sprintf("%d", r.cfg.MaxCommitFilesWork+1)
	out, code, err := r.cfg.RunGit(ctx, repo.Root, []string{"rev-list", "-n", limitArg, head.HeadCommit})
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
	shas := strings.Fields(string(out))
	if len(shas) > r.cfg.MaxCommitFilesWork {
		return nil, gaps, ErrWorkBudget
	}

	var all []recordrelations.GitCommitFilesRow
	for _, sha := range shas {
		if err := ctx.Err(); err != nil {
			return nil, gaps, err
		}
		rows, unreadable, err := r.diffCommitFiles(ctx, repo.Root, subPrefix, sha, pathFilter, hasPathFilter)
		if err != nil {
			return nil, gaps, err
		}
		if unreadable {
			gaps = append(gaps, Gap{Reason: ReasonLedgerUnavailable, Subject: sha, Count: 1})
			continue
		}
		all = append(all, rows...)
		if len(all) > r.cfg.MaxCommitFileRows {
			return nil, gaps, ErrWorkBudget
		}
	}
	return all, gaps, nil
}

type nameStatusEntry struct {
	status  string
	path    string
	oldPath string
}

type numstatEntry struct {
	binary  bool
	added   int64
	deleted int64
}

func (r *Reader) diffCommitFiles(ctx context.Context, repoRoot, subPrefix, sha, pathFilter string, hasPathFilter bool) ([]recordrelations.GitCommitFilesRow, bool, error) {
	statusOut, statusCode, err := r.cfg.RunGit(ctx, repoRoot, []string{
		"diff-tree", "--root", "-m", "--first-parent", "--no-commit-id", "-r", "-M", "-C", "-z", "--name-status", sha,
	})
	if err != nil {
		if isContextError(err) {
			return nil, false, err
		}
		return nil, true, nil
	}
	if statusCode != 0 {
		return nil, true, nil
	}

	entries := parseNameStatusZ(statusOut)
	if len(entries) == 0 {
		return nil, false, nil
	}

	numOut, numCode, err := r.cfg.RunGit(ctx, repoRoot, []string{
		"diff-tree", "--root", "-m", "--first-parent", "--no-commit-id", "-r", "-M", "-C", "-z", "--numstat", sha,
	})
	if err != nil {
		if isContextError(err) {
			return nil, false, err
		}
		return nil, true, nil
	}
	var stats map[string]numstatEntry
	if numCode == 0 {
		stats = parseNumstatZ(numOut)
	}

	rows := make([]recordrelations.GitCommitFilesRow, 0, len(entries))
	for _, entry := range entries {
		mappedPath, ok := r.mapRepoPath(entry.path, subPrefix)
		if !ok {
			continue
		}
		if hasPathFilter && mappedPath != pathFilter {
			continue
		}
		var oldPtr *string
		if entry.oldPath != "" {
			if mappedOld, ok := r.mapRepoPath(entry.oldPath, subPrefix); ok {
				oldPtr = &mappedOld
			}
		}
		var addedPtr, deletedPtr *int64
		if st, ok := stats[entry.path]; ok && !st.binary {
			a, d := st.added, st.deleted
			addedPtr, deletedPtr = &a, &d
		}
		rows = append(rows, recordrelations.GitCommitFilesRow{
			RootId:  r.cfg.RootID,
			Sha:     sha,
			Path:    mappedPath,
			Status:  entry.status,
			OldPath: oldPtr,
			Added:   addedPtr,
			Deleted: deletedPtr,
		})
	}
	return rows, false, nil
}

func parseNameStatusZ(raw []byte) []nameStatusEntry {
	if len(raw) == 0 {
		return nil
	}
	tokens := bytes.Split(raw, []byte{0})
	var out []nameStatusEntry
	for i := 0; i < len(tokens); {
		tok := string(tokens[i])
		if tok == "" {
			i++
			continue
		}
		code := normalizeDiffStatus(tok)
		if code == "R" || code == "C" {
			if i+2 >= len(tokens) {
				break
			}
			out = append(out, nameStatusEntry{
				status:  code,
				oldPath: string(tokens[i+1]),
				path:    string(tokens[i+2]),
			})
			i += 3
			continue
		}
		if i+1 >= len(tokens) {
			break
		}
		out = append(out, nameStatusEntry{
			status: code,
			path:   string(tokens[i+1]),
		})
		i += 2
	}
	return out
}

func normalizeDiffStatus(raw string) string {
	if raw == "" {
		return "M"
	}
	switch raw[0] {
	case 'A':
		return "A"
	case 'D':
		return "D"
	case 'R':
		return "R"
	case 'C':
		return "C"
	default:
		return "M"
	}
}

func parseNumstatZ(raw []byte) map[string]numstatEntry {
	if len(raw) == 0 {
		return nil
	}
	tokens := bytes.Split(raw, []byte{0})
	out := make(map[string]numstatEntry)
	for i := 0; i < len(tokens); {
		tok := string(tokens[i])
		if tok == "" {
			i++
			continue
		}
		parts := strings.SplitN(tok, "\t", 3)
		if len(parts) < 3 {
			i++
			continue
		}
		entry := parseNumstatCounts(parts[0], parts[1])
		if parts[2] == "" {
			// Rename/copy format in --numstat -z: "<add>\t<del>\t\0<old>\0<new>\0".
			if i+2 >= len(tokens) {
				break
			}
			newPath := string(tokens[i+2])
			out[newPath] = entry
			i += 3
			continue
		}
		out[parts[2]] = entry
		i++
	}
	return out
}

func parseNumstatCounts(addedStr, deletedStr string) numstatEntry {
	if addedStr == "-" || deletedStr == "-" {
		return numstatEntry{binary: true}
	}
	added, errA := strconv.ParseInt(addedStr, 10, 64)
	deleted, errD := strconv.ParseInt(deletedStr, 10, 64)
	if errA != nil || errD != nil {
		return numstatEntry{binary: true}
	}
	return numstatEntry{added: added, deleted: deleted}
}
