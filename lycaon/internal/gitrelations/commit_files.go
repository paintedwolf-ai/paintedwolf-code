package gitrelations

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// CommitFiles computes git_commit_files lazily per commit. When sha is pinned,
// membership in the actor's view is verified and only that commit is inspected;
// all paths enforce aggregate work and output budgets.
func (r *Reader) CommitFiles(ctx context.Context, req recordrelations.Request) ([]recordrelations.GitCommitFilesRow, []recordrelations.Incomplete, error) {
	ctx = scoped(ctx)
	if !r.matchesRootFilter(req) {
		return nil, nil, nil
	}
	state, repo, subPrefix := r.discover()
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

	var pathFilter, repoPathFilter string
	hasPathFilter := false
	if pv, ok := req.Equal["path"]; ok {
		s, isStr := pv.(string)
		if !isStr {
			return nil, gaps, nil
		}
		mapped, ok := r.toRepoPath(s, subPrefix)
		if !ok {
			if unnameable(s, "") {
				gaps = r.unlisted(gaps, 1)
			}
			return nil, gaps, nil
		}
		pathFilter = s
		repoPathFilter = mapped
		hasPathFilter = true
	}

	if shaVal, hasSHA := req.Equal["sha"]; hasSHA {
		return r.commitFilesForSHA(ctx, repo.Root, subPrefix, view.tipSHA, shaVal, pathFilter, hasPathFilter, req, gaps)
	}

	limitArg := fmt.Sprintf("%d", r.cfg.MaxCommitFilesWork+1)
	revArgs := []string{"rev-list", "-n", limitArg}
	if hasPathFilter || subPrefix != "" {
		// Disable history simplification (--full-history) so path-limited and
		// subdirectory scans preserve reachable side-branch commits even when a
		// merge retains P1's tree, and include --show-pulls so merges that adopt
		// P2's tree unchanged (differing from P1) are also preserved, matching
		// unfiltered and pinned-SHA first-parent diffs.
		revArgs = append(revArgs, "--full-history", "--show-pulls")
	}
	revArgs = append(revArgs, view.tipSHA)
	if hasPathFilter {
		revArgs = append(revArgs, "--", ":(literal)"+repoPathFilter)
	} else if subPrefix != "" {
		revArgs = append(revArgs, "--", ":(literal)"+subPrefix)
	}
	out, code, err := r.runBounded(ctx, repo.Root, revArgs)
	if err != nil {
		if errors.Is(err, ErrWorkBudget) {
			return nil, nil, workLimit("git_commit_files", req, "sha", "path")
		}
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
	shas := strings.Fields(string(out))
	if len(shas) > r.cfg.MaxCommitFilesWork {
		return nil, nil, workLimit("git_commit_files", req, "sha", "path")
	}

	var all []recordrelations.GitCommitFilesRow
	var skipped int64
	for _, sha := range shas {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if !isCanonicalHex(sha) {
			gaps = append(gaps, recordrelations.Incomplete{
				Reason:  recordrelations.ReasonLedgerUnavailable,
				Subject: r.cfg.RootID,
				Count:   1,
			})
			continue
		}
		if err := r.chargeCommit(ctx); err != nil {
			if errors.Is(err, ErrWorkBudget) {
				return nil, nil, workLimit("git_commit_files", req, "sha", "path")
			}
			return nil, nil, err
		}
		diff, unreadable, err := r.diffCommitFiles(ctx, repo.Root, subPrefix, sha, pathFilter, hasPathFilter, req)
		if err != nil {
			return nil, nil, err
		}
		if unreadable {
			gaps = append(gaps, recordrelations.Incomplete{
				Reason:  recordrelations.ReasonLedgerUnavailable,
				Subject: sha,
				Count:   1,
			})
			continue
		}
		all = append(all, diff.rows...)
		skipped += diff.unnameable
	}
	return all, r.unlisted(gaps, skipped), nil
}

func (r *Reader) commitFilesForSHA(ctx context.Context, repoRoot, subPrefix, tipSHA string, shaVal any, pathFilter string, hasPathFilter bool, req recordrelations.Request, gaps []recordrelations.Incomplete) ([]recordrelations.GitCommitFilesRow, []recordrelations.Incomplete, error) {
	sha, ok := shaVal.(string)
	if !ok || len(sha) != len(tipSHA) || !isCanonicalHex(sha) {
		return nil, gaps, nil
	}
	if err := r.chargeCommit(ctx); err != nil {
		return nil, nil, err
	}
	reachable, unreadable, err := r.isReachableFrom(ctx, repoRoot, sha, tipSHA)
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
	diff, unreadable, err := r.diffCommitFiles(ctx, repoRoot, subPrefix, sha, pathFilter, hasPathFilter, req)
	if err != nil {
		return nil, nil, err
	}
	if unreadable {
		gaps = append(gaps, recordrelations.Incomplete{
			Reason:  recordrelations.ReasonLedgerUnavailable,
			Subject: sha,
			Count:   1,
		})
	}
	return diff.rows, r.unlisted(gaps, diff.unnameable), nil
}

// commitDiff is one commit's visible files, and how many this host cannot name.
type commitDiff struct {
	rows       []recordrelations.GitCommitFilesRow
	unnameable int64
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

func (r *Reader) diffCommitFiles(ctx context.Context, repoRoot, subPrefix, sha, pathFilter string, hasPathFilter bool, req recordrelations.Request) (commitDiff, bool, error) {
	// Never pass a destination pathspec before -M -C rename/copy detection:
	// excluding the source path turns renames into additions and alters
	// old_path and line counts. Use `git log -1 --first-parent -m --format=`
	// (not `diff-tree`, which ignores `--first-parent` with `-m`) so merges
	// diff strictly against their first parent and root commits emit additions.
	baseArgs := []string{"log", "-1", "--first-parent", "-m", "--format=", "-r", "-M", "-C", "-z"}
	statusArgs := append(append([]string(nil), baseArgs...), "--name-status", sha)
	statusOut, statusCode, err := r.runBounded(ctx, repoRoot, statusArgs)
	if err != nil {
		if isFatalError(ctx, err) {
			return commitDiff{}, false, err
		}
		return commitDiff{}, true, nil
	}
	if statusCode != 0 {
		return commitDiff{}, true, nil
	}

	entries, malformed := parseNameStatusZ(statusOut)
	if malformed {
		return commitDiff{}, true, nil
	}
	if len(entries) == 0 {
		return commitDiff{}, false, nil
	}

	numArgs := append(append([]string(nil), baseArgs...), "--numstat", sha)
	numOut, numCode, err := r.runBounded(ctx, repoRoot, numArgs)
	if err != nil {
		if isFatalError(ctx, err) {
			return commitDiff{}, false, err
		}
		return commitDiff{}, true, nil
	}
	if numCode != 0 {
		return commitDiff{}, true, nil
	}
	stats, numMalformed := parseNumstatZ(numOut)
	if numMalformed {
		return commitDiff{}, true, nil
	}

	var diff commitDiff
	for _, entry := range entries {
		mappedPath, ok := r.mapRepoPath(entry.path, subPrefix)
		if !ok {
			if !hasPathFilter && unnameable(entry.path, subPrefix) {
				diff.unnameable++
			}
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
		diff.rows = append(diff.rows, recordrelations.GitCommitFilesRow{
			RootId:  r.cfg.RootID,
			Sha:     sha,
			Path:    mappedPath,
			Status:  entry.status,
			OldPath: oldPtr,
			Added:   addedPtr,
			Deleted: deletedPtr,
		})
	}
	if err := r.chargeCommitFiles(ctx, len(diff.rows)); err != nil {
		if errors.Is(err, ErrWorkBudget) {
			return commitDiff{}, false, workLimit("git_commit_files", req, "sha", "path")
		}
		return commitDiff{}, false, err
	}
	return diff, false, nil
}

func parseNameStatusZ(raw []byte) ([]nameStatusEntry, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	// diff-tree -z terminates every entry with NUL, so the last split token is empty.
	if raw[len(raw)-1] != 0 {
		return nil, true
	}
	tokens := bytes.Split(raw[:len(raw)-1], []byte{0})
	var out []nameStatusEntry
	for i := 0; i < len(tokens); {
		tok := string(tokens[i])
		if tok == "" {
			return nil, true
		}
		code := normalizeDiffStatus(tok)
		if code == "R" || code == "C" {
			if i+2 >= len(tokens) {
				return nil, true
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
			return nil, true
		}
		out = append(out, nameStatusEntry{
			status: code,
			path:   string(tokens[i+1]),
		})
		i += 2
	}
	return out, false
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

func parseNumstatZ(raw []byte) (map[string]numstatEntry, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	if raw[len(raw)-1] != 0 {
		return nil, true
	}
	tokens := bytes.Split(raw[:len(raw)-1], []byte{0})
	out := make(map[string]numstatEntry)
	for i := 0; i < len(tokens); {
		tok := string(tokens[i])
		if tok == "" {
			return nil, true
		}
		parts := strings.SplitN(tok, "\t", 3)
		if len(parts) < 3 {
			return nil, true
		}
		entry := parseNumstatCounts(parts[0], parts[1])
		if parts[2] == "" {
			if i+2 >= len(tokens) {
				return nil, true
			}
			newPath := string(tokens[i+2])
			out[newPath] = entry
			i += 3
			continue
		}
		out[parts[2]] = entry
		i++
	}
	return out, false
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
