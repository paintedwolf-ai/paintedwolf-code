package gitrelations

import (
	"bytes"
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// Status reads git_status for the root's working tree, combining Git index and
// worktree status with unsaved editor drafts for visible root paths.
func (r *Reader) Status(ctx context.Context, req recordrelations.Request) ([]recordrelations.GitStatusRow, []recordrelations.Incomplete, error) {
	if !r.matchesRootFilter(req) {
		return nil, nil, nil
	}
	state, repo, subPrefix := r.discover()
	if state == gitstate.RepoAbsent {
		return nil, nil, nil
	}
	gaps := r.shallowGaps(state, repo)
	if state == gitstate.RepoUnreadable || r.cfg.ViewUnavailable {
		if r.cfg.ViewUnavailable && len(gaps) == 0 {
			gaps = append(gaps, recordrelations.Incomplete{
				Reason:  recordrelations.ReasonLedgerUnavailable,
				Subject: r.cfg.RootID,
				Count:   1,
			})
		}
		return nil, gaps, nil
	}

	var pathFilter string
	hasPathFilter := false
	if pv, ok := req.Equal["path"]; ok {
		s, isStr := pv.(string)
		if !isStr {
			return nil, gaps, nil
		}
		if _, kind := r.toRepoPath(s, subPrefix); kind != repoPathVisible {
			if kind == repoPathUnnameable {
				gaps = r.unlisted(gaps, 1)
			}
			return nil, gaps, nil
		}
		pathFilter = s
		hasPathFilter = true
	}

	// Never restrict git status by destination pathspec before rename detection:
	// excluding the source path turns a staged rename into an addition and
	// interprets pathspec metacharacters. Filter post-parse instead.
	out, code, err := r.runBounded(ctx, repo.Root, gitstate.StatusArgs())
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

	var drafts map[string]bool
	if r.cfg.DraftPaths != nil {
		d, err := r.cfg.DraftPaths(ctx)
		if err != nil {
			return nil, nil, err
		}
		drafts = d
	}

	entries, malformed := parsePorcelainStatusZ(out)
	if malformed {
		gaps = append(gaps, recordrelations.Incomplete{
			Reason:  recordrelations.ReasonLedgerUnavailable,
			Subject: r.cfg.RootID,
			Count:   1,
		})
	}

	byPath := make(map[string]recordrelations.GitStatusRow)
	var skipped int64
	for _, entry := range entries {
		mapped, idxStatus, wtStatus, emit, unlisted := r.projectStatusEntry(entry, subPrefix, pathFilter, hasPathFilter)
		skipped += unlisted
		if !emit {
			continue
		}
		existing, exists := byPath[mapped]
		if !exists && len(byPath) >= r.cfg.MaxStatusEntries {
			return nil, nil, ErrWorkBudget
		}
		var hasDraft int64
		if drafts[mapped] {
			hasDraft = 1
		}
		row := recordrelations.GitStatusRow{
			RootId:         r.cfg.RootID,
			Path:           mapped,
			IndexStatus:    idxStatus,
			WorktreeStatus: wtStatus,
			HasEditorDraft: hasDraft,
		}
		if exists {
			row.IndexStatus = mergeStatusField(existing.IndexStatus, row.IndexStatus)
			row.WorktreeStatus = mergeStatusField(existing.WorktreeStatus, row.WorktreeStatus)
		}
		byPath[mapped] = row
	}

	for draftPath := range drafts {
		if hasPathFilter && draftPath != pathFilter {
			continue
		}
		if r.cfg.PathVisible != nil && !r.cfg.PathVisible(draftPath) {
			continue
		}
		if existing, ok := byPath[draftPath]; ok {
			existing.HasEditorDraft = 1
			byPath[draftPath] = existing
			continue
		}
		if len(byPath) >= r.cfg.MaxStatusEntries {
			return nil, nil, ErrWorkBudget
		}
		byPath[draftPath] = recordrelations.GitStatusRow{
			RootId:         r.cfg.RootID,
			Path:           draftPath,
			IndexStatus:    "",
			WorktreeStatus: "",
			HasEditorDraft: 1,
		}
	}

	paths := make([]string, 0, len(byPath))
	for p := range byPath {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	rows := make([]recordrelations.GitStatusRow, 0, len(paths))
	for _, p := range paths {
		rows = append(rows, byPath[p])
	}
	return rows, r.unlisted(gaps, skipped), nil
}

type porcelainStatusEntry struct {
	indexStatus    string
	worktreeStatus string
	path           string
	oldPath        string
}

func (r *Reader) projectStatusEntry(entry porcelainStatusEntry, subPrefix, pathFilter string, hasPathFilter bool) (string, string, string, bool, int64) {
	dstPath, dstKind := r.mapRepoPath(entry.path, subPrefix)
	hasOld := entry.oldPath != ""
	var srcPath string
	var srcKind repoPathKind
	if hasOld {
		srcPath, srcKind = r.mapRepoPath(entry.oldPath, subPrefix)
	}

	if dstKind == repoPathVisible {
		if hasPathFilter && dstPath != pathFilter {
			return "", "", "", false, 0
		}
		var unlisted int64
		if hasOld && srcKind == repoPathUnnameable {
			unlisted++
		}
		return dstPath, entry.indexStatus, entry.worktreeStatus, true, unlisted
	}

	if hasOld && srcKind == repoPathVisible {
		if hasPathFilter && srcPath != pathFilter {
			return "", "", "", false, 0
		}
		var unlisted int64
		if dstKind == repoPathUnnameable {
			unlisted++
		}
		idx, wt := "", ""
		if entry.indexStatus == "R" {
			idx = "D"
		}
		if entry.worktreeStatus == "R" {
			wt = "D"
		}
		if idx == "" && wt == "" {
			return "", "", "", false, unlisted
		}
		return srcPath, idx, wt, true, unlisted
	}

	if hasPathFilter {
		return "", "", "", false, 0
	}
	var unlisted int64
	if dstKind == repoPathUnnameable {
		unlisted++
	}
	if hasOld && srcKind == repoPathUnnameable {
		unlisted++
	}
	return "", "", "", false, unlisted
}

func parsePorcelainStatusZ(raw []byte) ([]porcelainStatusEntry, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	if raw[len(raw)-1] != 0 {
		return nil, true
	}
	tokens := bytes.Split(raw[:len(raw)-1], []byte{0})
	var out []porcelainStatusEntry
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if len(tok) < 4 || tok[2] != ' ' {
			return out, true
		}
		x, y := tok[0], tok[1]
		entry := porcelainStatusEntry{
			indexStatus:    statusChar(x),
			worktreeStatus: statusChar(y),
			path:           string(tok[3:]),
		}
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			if i+1 >= len(tokens) {
				return out, true
			}
			i++
			entry.oldPath = string(tokens[i])
		}
		out = append(out, entry)
	}
	return out, false
}

func statusChar(b byte) string {
	if b == ' ' {
		return ""
	}
	return string(b)
}

// mergeStatusField joins two status letters for the same column when Git emits
// paired porcelain records for one path (for example "D " followed by "??").
func mergeStatusField(existing, incoming string) string {
	switch {
	case existing == "":
		return incoming
	case incoming == "":
		return existing
	case existing == "?" || existing == "!":
		return incoming
	case incoming == "?" || incoming == "!":
		return existing
	default:
		return incoming
	}
}
