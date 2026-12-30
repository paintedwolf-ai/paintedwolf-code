package gitadmin

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/prompts"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// HandleGitCommitMessage drafts a commit message from the current diff via the lite model.
func (s *Handler) HandleGitCommitMessage(w http.ResponseWriter, r *http.Request) {
	mgr := s.diffManager()
	target, ok := s.requireGitCheckoutTarget(w, r)
	if !ok {
		return
	}
	diff, err := combinedDiff(r.Context(), mgr, target.Repo.Toplevel)
	if err != nil {
		s.gitCommandFailed(w, r, wire.ApiErrorCodeGitDraftFailed, "could not read repository changes to draft a commit message", err)
		return
	}
	if strings.TrimSpace(diff) == "" {
		s.responses.Fail(w, wire.ApiErrorCodeGitNoChanges, "no changes to summarize")
		return
	}
	headSHA, _ := mgr.HeadSHA(r.Context(), target.Repo.Toplevel)
	ctx := curationctx.WithSession(r.Context(), curationctx.Session{
		SessionID:  strings.TrimSpace(r.URL.Query().Get("session_id")),
		ProjectID:  target.BaseProject.ID,
		ProjectDir: target.Repo.Toplevel,
	})
	msg, err := s.draftCommitMessage(ctx, target.Repo.Toplevel, diff)
	if err != nil {
		s.responses.Fail(w, wire.ApiErrorCodeGitDraftFailed, "could not draft a commit message")
		return
	}
	httpio.WriteJSON(w, http.StatusOK, wire.GitCommitMessageResponse{
		WorktreeID: target.Checkout.ID,
		HeadSHA:    headSHA,
		Message:    msg,
	})
}

func (s *Handler) diffManager() git.GitManager {
	if s.Board != nil && s.Board.Git != nil {
		return s.Board.Git
	}
	return s.git
}

// combinedDiff concatenates staged, unstaged, and untracked hunks for the commit-message draftsman.
func combinedDiff(ctx context.Context, mgr git.GitManager, dir string) (string, error) {
	staged, err := mgr.Diff(ctx, dir, git.GitDiffOpts{Staged: true})
	if err != nil {
		return "", err
	}
	unstaged, err := mgr.Diff(ctx, dir, git.GitDiffOpts{})
	if err != nil {
		return "", err
	}
	untracked, err := mgr.UntrackedDiff(ctx, dir)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(staged)
	if unstaged != "" {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(unstaged)
	}
	if untracked != "" {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(untracked)
	}
	return b.String(), nil
}

// errEmptyDraft reports a lite model that answered with nothing usable.
var errEmptyDraft = errors.New("lite model returned an empty draft")

// draftCommitMessage summarizes a diff into a single subject line via the lite model.
func (s *Handler) draftCommitMessage(ctx context.Context, dir, diff string) (string, error) {
	summarizer := s.CommitDrafter
	if summarizer == nil {
		if !s.LLMService.UtilityCallsEnabled() {
			return "", compaction.ErrNoLiteProvider
		}
		summarizer = s.LLMService.BindSummarizer(&llm.RegistrySummarizer{
			Scope:        llm.SettingsScopeGlobal,
			ProjectDir:   dir,
			Cost:         s.Sessions.Coordinator.Model.Cost,
			Fallback:     compaction.UnavailableSummarizer{},
			Purpose:      "commit_draft",
			ProducerKind: modelcall.ProducerCommitDraft,
			Class:        llm.UtilityClassRequested,
		})
	}
	system, err := prompts.RenderUtilityPrompt(ctx, guidance.UtilityCommitMessageSystemRef, nil)
	if err != nil {
		return "", err
	}
	msg, err := summarizer.Summarize(ctx, system, diff, 120)
	if err != nil {
		return "", err
	}
	if msg = firstLine(msg); msg == "" {
		return "", errEmptyDraft
	}
	return msg, nil
}

// firstLine trims a model reply to a single subject line.
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[:idx]
	}
	return strings.TrimSpace(strings.Trim(s, "`\"'"))
}
