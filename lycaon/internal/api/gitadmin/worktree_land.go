package gitadmin

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/refusal"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/project/worktrees"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type worktreeLander interface {
	LandWorktree(ctx context.Context, req git.WorktreeLandRequest) (int, error)
}

func (s *Handler) landManager() worktreeLander {
	if s.landOps != nil {
		return s.landOps
	}
	return s.git
}

func (s *Handler) HandleGitWorktreeLand(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(chi.URLParam(r, "id"))
	mgr := s.landManager()
	unlock, ok := s.acquireIdleMutation(w, sessionID)
	if !ok {
		return
	}
	defer unlock()

	scope, ok := s.resolveWorktreeScope(w, r, sessionID)
	if !ok {
		return
	}
	if !scope.bound || scope.binding == nil {
		s.responses.Fail(w, wire.ApiErrorCodeWorktreeNotBound, "This chat has no worktree.")
		return
	}
	b := scope.binding
	ahead, err := mgr.LandWorktree(r.Context(), git.WorktreeLandRequest{
		BaseDir: b.Toplevel, BaseBranch: b.BaseBranch,
		WorktreePath: b.WorktreePath, Branch: b.Branch,
	})
	if err != nil {
		if switched, ok := errors.AsType[*git.WorktreeBranchError](err); ok {
			s.responses.Refuse(w, refusal.WorktreeBranchChanged{Branch: switched.Want, Current: switched.Current})
			return
		}
		var blocked *git.WorktreeLandError
		if errors.As(err, &blocked) {
			switch blocked.Reason {
			case "worktree_stale":
				s.responses.Refuse(w, refusal.WorktreeStale{})
			case "merge_failed":
				s.responses.Logger.WarnContext(r.Context(), "worktree merge failed", "session_id", sessionID, "err", err)
				s.writeLandBlocked(w, b.BaseBranch, blocked.Reason, landBlockedFacts{gitLine: blocked.GitLine()})
			case "worktree_dirty":
				s.responses.Fail(w, wire.ApiErrorCodeWorktreeDirty, "The worktree has uncommitted changes. Commit or discard them first.")
			default:
				s.writeLandBlocked(w, b.BaseBranch, blocked.Reason, landBlockedFacts{current: blocked.CurrentBranch})
			}
			return
		}
		if paths := ignoredInTheWay(err); len(paths) > 0 {
			s.writeLandBlocked(w, b.BaseBranch, string(git.RefusedIgnoredFilesInTheWay), landBlockedFacts{conflicts: paths})
			return
		}
		var conflict *git.MergeConflictError
		if errors.As(err, &conflict) {
			s.writeLandBlocked(w, b.BaseBranch, "conflict", landBlockedFacts{conflicts: conflict.Paths, pathsUnavailable: conflict.PathsUnavailable})
			return
		}
		s.responses.InternalError(w, r, err)
		return
	}
	if s.Worktrees != nil {
		_, _ = s.Worktrees.Refresh(context.WithoutCancel(r.Context()), worktrees.RepoSpec{
			ProjectID: scope.project.ID,
			RepoID:    b.RepoID,
			Toplevel:  b.Toplevel,
		})
	}
	if ahead == 0 {
		httpio.WriteJSON(w, http.StatusOK, wire.GitWorktreeLandResult{
			Landed:     false,
			BaseBranch: b.BaseBranch,
			Commits:    0,
			Reason:     "nothing_to_land",
			Conflicts:  []string{},
		})
		return
	}

	httpio.WriteJSON(w, http.StatusOK, wire.GitWorktreeLandResult{
		Landed:     true,
		BaseBranch: b.BaseBranch,
		Commits:    ahead,
		Reason:     "",
		Conflicts:  []string{},
	})
}

type landBlockedFacts struct {
	current          string
	gitLine          string
	conflicts        []string
	pathsUnavailable bool
}

// writeLandBlocked answers a refused landing. facts are what its notice names
// for the reason; empty values are omitted.
func (s *Handler) writeLandBlocked(w http.ResponseWriter, baseBranch, reason string, facts landBlockedFacts) {
	conflicts := facts.conflicts
	if conflicts == nil {
		conflicts = []string{}
	}
	ctx := map[string]any{
		"reason":      reason,
		"base_branch": baseBranch,
		"landed":      false,
		"commits":     0,
		"conflicts":   conflicts,
	}
	if facts.current != "" {
		ctx["current"] = facts.current
	}
	if facts.gitLine != "" {
		ctx["git_line"] = facts.gitLine
	}
	if facts.pathsUnavailable {
		ctx["conflicts_unavailable"] = true
	}
	s.responses.FailDetails(w, wire.ApiErrorCodeWorktreeLandBlocked, ctx, "worktree land blocked")
}
