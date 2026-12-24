package gitadmin

import (
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/project"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// gitBranchListMax caps the branch picker list.
const gitBranchListMax = 200

// gitCommandFailed answers a refused git command with host copy; git's own
// output stays in the log because it can carry remote URLs and paths.
func (s *Handler) gitCommandFailed(w http.ResponseWriter, r *http.Request, code wire.ApiErrorCode, message string, err error) {
	s.responses.Logger.WarnContext(r.Context(), "git command failed", "code", code, "path", r.URL.Path, "err", err)
	s.responses.Fail(w, code, message)
}

// HandleGitBranches lists the repository's local branches for the Git tab picker.
func (s *Handler) HandleGitBranches(w http.ResponseWriter, r *http.Request) {
	mgr := s.git
	target, ok := s.requireGitCheckoutTarget(w, r)
	if !ok {
		return
	}
	branches, err := mgr.Branches(r.Context(), target.Repo.Toplevel, gitBranchListMax)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	out := make([]wire.GitBranchEntry, 0, len(branches))
	for _, b := range branches {
		out = append(out, wire.GitBranchEntry{Name: b.Name, Current: b.Current})
	}
	httpio.WriteJSON(w, http.StatusOK, wire.GitBranchesView{
		WorktreeID: target.Checkout.ID,
		Branches:   out,
	})
}

// HandleGitCheckout switches to a branch, creating it first when create is set.
func (s *Handler) HandleGitCheckout(w http.ResponseWriter, r *http.Request) {
	var req wire.GitCheckoutRequest
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	if !r.URL.Query().Has("worktree_id") {
		if sessionID := strings.TrimSpace(r.URL.Query().Get("session_id")); sessionID != "" {
			_, bound, err := s.SessionStore.GetWorktreeBinding(r.Context(), sessionID)
			if err != nil {
				s.responses.InternalError(w, r, err)
				return
			}
			if bound {
				s.responses.Fail(w, wire.ApiErrorCodeGitCheckoutFailed, "This chat stays on its worktree branch. Return to the project folder before switching branches.")
				return
			}
		}
	}
	target, ok := s.requireGitCheckoutTarget(w, r)
	if !ok {
		return
	}
	if target.BoundToSession || target.BoundToAny {
		s.responses.Fail(w, wire.ApiErrorCodeGitCheckoutFailed, "This chat stays on its worktree branch. Return to the project folder before switching branches.")
		return
	}
	if strings.TrimSpace(req.Branch) == "" {
		s.responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest, map[string]any{"field": "branch"}, "branch is required")
		return
	}
	var expectedHead *string
	if strings.TrimSpace(req.ExpectedHead) != "" {
		v := strings.TrimSpace(req.ExpectedHead)
		expectedHead = &v
	}
	ctx := s.changeContext(r.Context(), target, expectedHead, 0)
	if _, err := s.operate(ctx, target, git.OperationRequest{Kind: "checkout", Branch: strings.TrimSpace(req.Branch), Create: req.Create}); err != nil {
		s.writeMutationGuardOrCommandError(w, r, wire.ApiErrorCodeGitCheckoutFailed, "Git could not switch branches.", err)
		return
	}
	s.ScheduleWorktreeRefresh(r.Context(), target.BaseProject.ID)
	httpio.WriteJSON(w, http.StatusOK, s.gitMutationResult(r.Context(), target.Repo, target.Checkout.ID))
}

// HandleGitDiscardReview tells a person what a discard would take away now.
func (s *Handler) HandleGitDiscardReview(w http.ResponseWriter, r *http.Request) {
	target, ok := s.requireGitCheckoutTarget(w, r)
	if !ok {
		return
	}
	work, err := s.git.UncommittedWork(r.Context(), target.Repo.Toplevel)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	project := target.ProjectedProject
	roots := historyRoots(project)
	// The review of an agent's change asks history the same.
	losesText := slices.ContainsFunc(work.Files, func(file git.UncommittedFile) bool {
		return file.Unreadable || !s.SourceLedger.Git.KeepsText(r.Context(), project.ID, roots, target.Repo.Toplevel, file.Path, file.Size)
	})
	httpio.WriteJSON(w, http.StatusOK, wire.GitDiscardReview{WorktreeID: target.Checkout.ID, LosesText: losesText, Version: work.Version})
}

// HandleGitDiscard returns the working tree to its last commit without
// untracked files, provided it is still what the person reviewed. History keeps
// the text each file held.
func (s *Handler) HandleGitDiscard(w http.ResponseWriter, r *http.Request) {
	target, ok := s.requireGitCheckoutTarget(w, r)
	if !ok {
		return
	}
	reviewed := strings.TrimSpace(r.URL.Query().Get("expected_version"))
	if reviewed == "" {
		s.responses.InvalidQueryParam(w, "expected_version", "is required")
		return
	}
	ctx := git.WithLockedVerify(s.changeContext(r.Context(), target, nil, 0), func(ctx context.Context) error {
		work, err := s.git.UncommittedWork(ctx, target.Repo.Toplevel)
		if err == nil && work.Version != reviewed {
			err = git.ErrExpectedHeadMismatch
		}
		return err
	})
	if _, err := s.operate(ctx, target, git.OperationRequest{Kind: "reset", Mode: "hard", IncludeUntracked: true}); err != nil {
		s.writeMutationGuardOrCommandError(w, r, wire.ApiErrorCodeGitDiscardFailed, "Git could not discard the changes.", err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, s.gitMutationResult(r.Context(), target.Repo, target.Checkout.ID))
}

// HandleGitPush publishes the current branch to its upstream or an explicit remote/ref.
func (s *Handler) HandleGitPush(w http.ResponseWriter, r *http.Request) {
	target, ok := s.requireGitCheckoutTarget(w, r)
	if !ok {
		return
	}
	remote := strings.TrimSpace(r.URL.Query().Get("remote"))
	ref := strings.TrimSpace(r.URL.Query().Get("ref"))
	if remote == "" && ref != "" {
		s.responses.InvalidQueryParam(w, "remote", "is required when ref is specified")
		return
	}
	ctx := s.changeContext(r.Context(), target, nil, 0)
	if err := s.exchange(ctx, target, "push", remote, ref); err != nil {
		s.writeMutationGuardOrCommandError(w, r, wire.ApiErrorCodeGitPushFailed, "Git could not push to the upstream branch.", err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, s.gitMutationResult(r.Context(), target.Repo, target.Checkout.ID))
}

// HandleGitPull fast-forwards the current branch from its upstream or an explicit remote/ref.
func (s *Handler) HandleGitPull(w http.ResponseWriter, r *http.Request) {
	target, ok := s.requireGitCheckoutTarget(w, r)
	if !ok {
		return
	}
	remote := strings.TrimSpace(r.URL.Query().Get("remote"))
	ref := strings.TrimSpace(r.URL.Query().Get("ref"))
	if remote == "" && ref != "" {
		s.responses.InvalidQueryParam(w, "remote", "is required when ref is specified")
		return
	}
	ctx := s.changeContext(r.Context(), target, nil, 0)
	err := s.exchange(ctx, target, "fetch", remote, ref)
	if err == nil {
		_, err = s.operate(ctx, target, git.OperationRequest{Kind: "merge", Mode: "ff_only", Ref: "FETCH_HEAD"})
	}
	if err != nil {
		s.writeMutationGuardOrCommandError(w, r, wire.ApiErrorCodeGitPullFailed, "Git could not pull from the upstream branch.", err)
		return
	}
	s.ScheduleWorktreeRefresh(r.Context(), target.BaseProject.ID)
	httpio.WriteJSON(w, http.StatusOK, s.gitMutationResult(r.Context(), target.Repo, target.Checkout.ID))
}

// HandleCreateGitRepo initializes a new git repository in the named project root.
func (s *Handler) HandleCreateGitRepo(w http.ResponseWriter, r *http.Request) {
	mgr := s.git
	var req wire.GitInitRequest
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	rootID := strings.TrimSpace(req.RootID)
	if rootID == "" {
		s.responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest, map[string]any{"field": "root_id"}, "root_id is required")
		return
	}
	p, ok := requestscope.ProjectByURLID(s.ProjectRegistry, s.responses, w, r)
	if !ok {
		return
	}
	var root *project.Root
	for i := range p.Roots {
		if p.Roots[i].ID == rootID {
			root = &p.Roots[i]
			break
		}
	}
	if root == nil {
		s.responses.Fail(w, wire.ApiErrorCodeRootNotFound, "root not found")
		return
	}
	if err := mgr.Init(s.personHistoryContext(r.Context(), p, ""), root.Path); err != nil {
		s.gitCommandFailed(w, r, wire.ApiErrorCodeGitInitFailed, "Git could not create a repository in this folder.", err)
		return
	}
	if s.RepoSetCache != nil {
		s.RepoSetCache.Invalidate(p.ID)
	}
	for _, repo := range s.LoadOrderedRepos(r.Context(), p, p.SourceRoots(), "", nil) {
		if !repo.Available {
			continue
		}
		for _, id := range repo.RootIDs {
			if id == rootID {
				entry := wire.GitRepoEntry{
					RepoID:    repo.ID,
					Label:     repo.Label,
					RootIDs:   append([]string(nil), repo.RootIDs...),
					Available: repo.Available,
				}
				s.populateGitRepoSummary(r.Context(), &entry, repo)
				httpio.WriteJSON(w, http.StatusCreated, entry)
				return
			}
		}
	}
	// Fail-soft: init succeeded but discovery has not yet surfaced the repo.
	entry := wire.GitRepoEntry{
		RepoID:        rootID,
		Label:         filepath.Base(root.Path),
		RootIDs:       []string{rootID},
		Available:     true,
		StatusPending: true,
	}
	httpio.WriteJSON(w, http.StatusCreated, entry)
}

// HandleGitCommit stages the requested paths (all changes when empty) and commits them.
func (s *Handler) HandleGitCommit(w http.ResponseWriter, r *http.Request) {
	mgr := s.git
	var req wire.GitCommitRequest
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	target, ok := s.requireGitCheckoutTarget(w, r)
	if !ok {
		return
	}
	if strings.TrimSpace(req.Message) == "" {
		s.responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest, map[string]any{"field": "message"}, "commit message is required")
		return
	}
	var expectedHead *string
	if strings.TrimSpace(req.ExpectedHead) != "" {
		v := strings.TrimSpace(req.ExpectedHead)
		expectedHead = &v
	}
	ctx := s.changeContext(r.Context(), target, expectedHead, req.ExpectedRevision)
	if _, err := mgr.Commit(ctx, target.Repo.Toplevel, git.GitCommitOpts{
		Message:    req.Message,
		Paths:      req.Paths,
		StagedOnly: req.StagedOnly,
		Sign:       req.Sign,
	}); err != nil {
		msg := "Git could not create the commit."
		if req.Sign {
			msg = "Git could not sign the commit."
		}
		s.writeMutationGuardOrCommandError(w, r, wire.ApiErrorCodeGitCommitFailed, msg, err)
		return
	}
	s.ScheduleWorktreeRefresh(r.Context(), target.BaseProject.ID)
	httpio.WriteJSON(w, http.StatusOK, s.gitMutationResult(r.Context(), target.Repo, target.Checkout.ID))
}

// HandleGitStash saves, applies, pops, or drops stash entries in the target checkout.
func (s *Handler) HandleGitStash(w http.ResponseWriter, r *http.Request) {
	var req wire.GitStashRequest
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	target, ok := s.requireGitCheckoutTarget(w, r)
	if !ok {
		return
	}
	var expectedHead *string
	if strings.TrimSpace(req.ExpectedHead) != "" {
		v := strings.TrimSpace(req.ExpectedHead)
		expectedHead = &v
	}
	ctx := s.changeContext(r.Context(), target, expectedHead, 0)
	ref := strings.TrimSpace(req.Ref)
	message := "Git could not update the stash."
	var err error
	switch action := strings.TrimSpace(req.Action); action {
	case "", "push":
		message = "Git could not stash the changes."
		_, err = s.operate(ctx, target, git.OperationRequest{Kind: "stash", Action: "save", Message: req.Message, IncludeUntracked: true})
	case "apply", "drop":
		_, err = s.operate(ctx, target, git.OperationRequest{Kind: "stash", Action: action, Ref: ref, ReinstateIndex: req.ReinstateIndex})
	case "pop":
		if ref == "" {
			ref = "stash@{0}"
		}
		message = "Git could not pop the stash."
		var applied git.OperationStatus
		applied, err = s.operate(ctx, target, git.OperationRequest{Kind: "stash", Action: "apply", Ref: ref, ReinstateIndex: req.ReinstateIndex})
		// Git keeps the entry while its changes conflict.
		if err == nil && applied != git.OperationConflicts {
			message = "Git applied the stash, then could not drop the stash entry."
			_, err = s.operate(ctx, target, git.OperationRequest{Kind: "stash", Action: "drop", Ref: ref})
		}
	default:
		s.responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest, map[string]any{"field": "action"}, "action must be push, apply, pop, or drop")
		return
	}
	if err != nil {
		s.writeMutationGuardOrCommandError(w, r, wire.ApiErrorCodeGitStashFailed, message, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, s.gitMutationResult(r.Context(), target.Repo, target.Checkout.ID))
}
