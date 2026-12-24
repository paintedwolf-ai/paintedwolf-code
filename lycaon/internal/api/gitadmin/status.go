package gitadmin

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/pagecursor"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	wire "github.com/lycaon/lycaon/pkg/api"
)

var gitChangesPages = pagecursor.For[int]("git_changes")

// HandleGitStatus returns the working-tree snapshot for the Den Git tab.
func (s *Handler) HandleGitStatus(w http.ResponseWriter, r *http.Request) {
	target, ok := s.requireGitCheckoutTarget(w, r)
	if !ok {
		return
	}
	summary, status := s.gitStatusSummary(r.Context(), target)
	httpio.WriteJSON(w, status, summary)
}

// HandleGitChanges returns one cached changed-path page.
func (s *Handler) HandleGitChanges(w http.ResponseWriter, r *http.Request) {
	target, ok := s.requireGitCheckoutTarget(w, r)
	if !ok {
		return
	}
	limit := 200
	if parsed, present, err := httpio.OptionalIntQuery(r, "limit", 1, 500); err != nil {
		s.responses.InvalidQuery(w, err)
		return
	} else if present {
		limit = parsed
	}
	scope := pagecursor.Scope(target.Repo.ID, target.Checkout.ID, target.Repo.Toplevel)
	offset := 0
	expectedRevision := uint64(0)
	if parsed, present, err := httpio.OptionalUint64Query(r, "revision", 1); err != nil {
		s.responses.InvalidQuery(w, err)
		return
	} else if present {
		expectedRevision = parsed
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("cursor")); raw != "" {
		cursorRevision, cursorOffset, err := gitChangesPages.DecodeAt(raw, scope, func(gen uint64) bool {
			return expectedRevision == 0 || gen == expectedRevision
		})
		if err != nil {
			s.responses.PageCursorError(w, r, "cursor", err)
			return
		}
		expectedRevision, offset = cursorRevision, cursorOffset
	}
	page, status, err := s.gitChangesPage(r.Context(), target.Repo, target.Checkout.ID, target.ProjectedProject.SourceRoots(), offset, limit, expectedRevision)
	if errors.Is(err, pagecursor.ErrExpired) {
		s.responses.PageCursorError(w, r, "cursor", pagecursor.ErrExpired)
		return
	}
	if err != nil {
		// Error responses must not contain a changes page.
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, status, page)
}

// gitStatusSummary maps the newest cached status generation. A repository with no
// snapshot answers 202; an aged one answers its values with refreshing set.
func (s *Handler) gitStatusSummary(ctx context.Context, target CheckoutTarget) (wire.GitStatusSummary, int) {
	repo, checkoutID := target.Repo, target.Checkout.ID
	rootIDs := append([]string(nil), repo.RootIDs...)
	if rootIDs == nil {
		rootIDs = []string{}
	}
	empty := wire.GitStatusSummary{
		Available:  repo.Available,
		RepoID:     repo.ID,
		WorktreeID: checkoutID,
		RootIDs:    rootIDs,
	}
	if !repo.Available || repo.Toplevel == "" {
		return empty, http.StatusOK
	}
	headSHA, _ := git.ReadHeadSHA(repo.Toplevel)
	branchName, _ := git.ReadBranch(repo.Toplevel)
	detached := branchName == "" && headSHA != ""
	cached, found, err := s.Board.StatusCache.PeekOrRevalidate(ctx, repo.Toplevel)
	if err != nil || !found || cached.Status == nil {
		empty.Refreshing = true
		empty.HeadSHA = headSHA
		empty.Detached = detached
		return empty, http.StatusAccepted
	}
	status := cached.Status
	branch := status.Branch
	if detached && (branch == "HEAD" || strings.HasPrefix(branch, "HEAD (")) {
		branch = ""
	}
	return wire.GitStatusSummary{
		Available:     true,
		RepoID:        repo.ID,
		WorktreeID:    checkoutID,
		RootIDs:       rootIDs,
		Revision:      cached.Revision,
		Refreshing:    !cached.CacheHit,
		Branch:        branch,
		HeadSHA:       headSHA,
		HeadShort:     status.HeadShort,
		Detached:      detached,
		Upstream:      status.Upstream,
		Ahead:         status.Ahead,
		Behind:        status.Behind,
		Dirty:         status.Dirty,
		StagedCount:   status.StagedCount,
		UnstagedCount: status.UnstagedCount,
		ChangedCount:  status.ChangedCount(),

		DiscardLosesText: s.discardLosesText(ctx, target, status),
	}, http.StatusOK
}

// discardLosesText reports whether discarding every change would lose the only
// copy of a text. The review of an agent's change asks history the same.
func (s *Handler) discardLosesText(ctx context.Context, target CheckoutTarget, status *git.GitStatus) bool {
	// History has no path for an unnamed file, so it kept none that is still here.
	if slices.ContainsFunc(status.Unnamed, func(code string) bool { return code[1] != 'D' }) {
		return true
	}
	project, dir := target.ProjectedProject, target.Repo.Toplevel
	roots := historyRoots(project)
	return slices.ContainsFunc(status.Files, func(file git.GitStatusEntry) bool {
		info, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(file.Path)))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return false
		}
		if err != nil {
			return true
		}
		// A discard leaves a nested repository alone.
		return !info.IsDir() && !s.SourceLedger.Git.KeepsText(ctx, project.ID, roots, dir, file.Path, info.Size())
	})
}

func (s *Handler) gitChangesPage(
	ctx context.Context,
	repo git.RepoRef,
	checkoutID string,
	roots []projectroot.RootRef,
	offset int,
	limit int,
	expectedRevision uint64,
) (wire.GitChangesPage, int, error) {
	empty := wire.GitChangesPage{RepoID: repo.ID, WorktreeID: checkoutID, Files: []wire.GitFileEntry{}}
	cached, found, err := s.Board.StatusCache.PeekOrRevalidate(ctx, repo.Toplevel)
	if err != nil {
		return empty, http.StatusInternalServerError, err
	}
	if !found || cached.Status == nil {
		empty.Refreshing = true
		return empty, http.StatusAccepted, nil
	}
	empty.Revision = cached.Revision
	if expectedRevision != 0 && cached.Revision != expectedRevision {
		return empty, http.StatusConflict, pagecursor.ErrExpired
	}
	empty.Refreshing = !cached.CacheHit
	if offset >= len(cached.Status.Files) {
		return empty, http.StatusOK, nil
	}
	end := min(offset+limit, len(cached.Status.Files))
	files := make([]wire.GitFileEntry, 0, end-offset)
	for _, file := range cached.Status.Files[offset:end] {
		rootID, rootRel := attributeChangedFile(repo.Toplevel, file.Path, roots)
		var oldRootID, oldRootRel string
		if file.OldPath != "" {
			oldRootID, oldRootRel = attributeChangedFile(repo.Toplevel, file.OldPath, roots)
		}
		files = append(files, wire.GitFileEntry{
			Path:                file.Path,
			Status:              file.Status,
			RootID:              rootID,
			RootRelativePath:    rootRel,
			OldPath:             file.OldPath,
			OldRootID:           oldRootID,
			OldRootRelativePath: oldRootRel,
		})
	}
	empty.Files = files
	if end < len(cached.Status.Files) {
		empty.NextCursor, err = gitChangesPages.EncodeAt(pagecursor.Scope(repo.ID, checkoutID, repo.Toplevel), cached.Revision, end)
		if err != nil {
			return empty, http.StatusInternalServerError, err
		}
	}
	return empty, http.StatusOK, nil
}

func (s *Handler) gitMutationResult(ctx context.Context, repo git.RepoRef, checkoutID string) wire.GitMutationResult {
	result := wire.GitMutationResult{RepoID: repo.ID, WorktreeID: checkoutID, Refreshing: true}
	if repo.Toplevel == "" {
		return result
	}
	result.HeadSHA, _ = s.git.HeadSHA(ctx, repo.Toplevel)
	s.Board.StatusCache.InvalidateWithSource(repo.Toplevel, repochange.SourceMutation)
	cached, found, _ := s.Board.StatusCache.PeekOrRevalidate(ctx, repo.Toplevel)
	if found {
		result.Revision = cached.Revision
	}
	return result
}

// attributeChangedFile picks the longest project root that contains the porcelain path.
func attributeChangedFile(toplevel, porcelainPath string, roots []projectroot.RootRef) (rootID, rootRel string) {
	abs := filepath.Clean(filepath.Join(toplevel, filepath.FromSlash(porcelainPath)))
	var (
		best    projectroot.RootRef
		bestLen int
		found   bool
		bestAbs string
	)
	for _, root := range roots {
		rootAbs, err := filepath.Abs(root.Path)
		if err != nil {
			continue
		}
		rootAbs = filepath.Clean(rootAbs)
		if !pathUnderRoot(abs, rootAbs) {
			continue
		}
		if !found || len(rootAbs) > bestLen {
			best = root
			bestLen = len(rootAbs)
			bestAbs = rootAbs
			found = true
		}
	}
	if !found {
		return "", ""
	}
	rel, err := filepath.Rel(bestAbs, abs)
	if err != nil {
		return best.ID, ""
	}
	return best.ID, filepath.ToSlash(rel)
}

func pathUnderRoot(abs, rootAbs string) bool {
	if abs == rootAbs {
		return true
	}
	prefix := rootAbs + string(filepath.Separator)
	return strings.HasPrefix(abs, prefix)
}
