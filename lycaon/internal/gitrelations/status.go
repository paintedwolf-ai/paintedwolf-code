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
func (r *Reader) Status(ctx context.Context, req recordrelations.Request) ([]recordrelations.GitStatusRow, []Gap, error) {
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

	out, code, err := r.cfg.RunGit(ctx, repo.Root, []string{
		"status", "--porcelain=v1", "-z", "--untracked-files=all",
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

	var drafts map[string]bool
	if r.cfg.DraftPaths != nil {
		d, err := r.cfg.DraftPaths(ctx)
		if err != nil {
			return nil, gaps, err
		}
		drafts = d
	}

	byPath := make(map[string]recordrelations.GitStatusRow)
	for _, entry := range parsePorcelainStatusZ(out) {
		mapped, ok := r.mapRepoPath(entry.path, subPrefix)
		if !ok {
			continue
		}
		var hasDraft int64
		if drafts[mapped] {
			hasDraft = 1
		}
		byPath[mapped] = recordrelations.GitStatusRow{
			RootId:         r.cfg.RootID,
			Path:           mapped,
			IndexStatus:    entry.indexStatus,
			WorktreeStatus: entry.worktreeStatus,
			HasEditorDraft: hasDraft,
		}
	}

	for draftPath := range drafts {
		if r.cfg.PathVisible != nil && !r.cfg.PathVisible(draftPath) {
			continue
		}
		if existing, ok := byPath[draftPath]; ok {
			existing.HasEditorDraft = 1
			byPath[draftPath] = existing
			continue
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
	return rows, gaps, nil
}

type porcelainStatusEntry struct {
	indexStatus    string
	worktreeStatus string
	path           string
}

func parsePorcelainStatusZ(raw []byte) []porcelainStatusEntry {
	if len(raw) == 0 {
		return nil
	}
	tokens := bytes.Split(raw, []byte{0})
	var out []porcelainStatusEntry
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if len(tok) < 4 || tok[2] != ' ' {
			continue
		}
		x, y := tok[0], tok[1]
		path := string(tok[3:])
		out = append(out, porcelainStatusEntry{
			indexStatus:    statusChar(x),
			worktreeStatus: statusChar(y),
			path:           path,
		})
		// Porcelain v1 -z appends the original path as the next NUL token for R/C.
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			i++
		}
	}
	return out
}

func statusChar(b byte) string {
	if b == ' ' {
		return ""
	}
	return string(b)
}
