package gitadmin

import (
	"context"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/taskgroup"
	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/worktrees"
	"github.com/lycaon/lycaon/internal/session"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
)

// Deps are the Git routes' dependencies, fixed at construction.
type Deps struct {
	// Board carries the Git manager, status cache, and repo brief warmer.
	Board *board.SnapshotBuilder
	// CommitDrafter replaces the lite model for commit drafts; nil uses LLMService.
	CommitDrafter   compaction.Summarizer
	Database        db.Handle
	LLMService      *llm.Service
	MutationGate    *project.MutationGate
	ProjectRegistry project.Registry
	RepoSetCache    *git.RepoSetCache
	SessionStore    *sessionstore.Repositories
	Sessions        *session.Host
	SourceLedger    *sourceledger.Store
	Worktrees       *worktrees.Inventory
	DataDir         string
}

type Handler struct {
	Board           *board.SnapshotBuilder
	CommitDrafter   compaction.Summarizer
	Database        db.Handle
	LLMService      *llm.Service
	MutationGate    *project.MutationGate
	ProjectRegistry project.Registry
	RepoSetCache    *git.RepoSetCache
	SessionStore    sessionstore.SessionRepository
	Sessions        *session.Host
	SourceLedger    *sourceledger.Store
	Worktrees       *worktrees.Inventory
	DataDir         string
	// git is the board's Git manager; worktree verbs need the concrete manager.
	git       *git.Manager
	responses *httpio.Responder
}

func New(responses *httpio.Responder, deps Deps) Handler {
	var manager *git.Manager
	if deps.Board != nil {
		manager, _ = deps.Board.Git.(*git.Manager)
	}
	httpio.RequireDependencies("gitadmin",
		httpio.Required{Name: "responses", Present: responses != nil},
		httpio.Required{Name: "Board", Present: deps.Board != nil},
		httpio.Required{Name: "Board.Git", Present: manager != nil},
		httpio.Required{Name: "Board.Repo", Present: deps.Board != nil && deps.Board.Repo != nil},
		httpio.Required{Name: "Board.StatusCache", Present: deps.Board != nil && deps.Board.StatusCache != nil},
		httpio.Required{Name: "LLMService", Present: deps.LLMService != nil},
		httpio.Required{Name: "ProjectRegistry", Present: deps.ProjectRegistry != nil},
		httpio.Required{Name: "SessionStore.Sessions", Present: deps.SessionStore != nil && deps.SessionStore.Sessions != nil},
		httpio.Required{Name: "Sessions", Present: deps.Sessions != nil},
		httpio.Required{Name: "SourceLedger", Present: deps.SourceLedger != nil},
	)
	wt := deps.Worktrees
	if wt == nil && deps.Database != nil {
		wt = worktrees.New(deps.Database, worktrees.Options{Git: manager})
	}
	return Handler{
		Board: deps.Board, CommitDrafter: deps.CommitDrafter, Database: deps.Database, LLMService: deps.LLMService,
		MutationGate: deps.MutationGate, ProjectRegistry: deps.ProjectRegistry, RepoSetCache: deps.RepoSetCache,
		SessionStore: deps.SessionStore.Sessions, Sessions: deps.Sessions, SourceLedger: deps.SourceLedger, Worktrees: wt, DataDir: deps.DataDir,
		git: manager, responses: responses,
	}
}

// ConcreteManager returns the concrete Git manager for repository index and worktree operations.
func (s *Handler) ConcreteManager() *git.Manager {
	if s == nil {
		return nil
	}
	return s.git
}

// ScheduleWorktreeRefresh marks a project's repository checkouts dirty for background reconciliation.
func (s *Handler) ScheduleWorktreeRefresh(ctx context.Context, projectID string) {
	if s == nil || s.Worktrees == nil {
		return
	}
	s.Worktrees.ScheduleRepoRefreshForProject(ctx, projectID)
}

// Manager returns the board's Git manager, the one every read goes through.
func (s *Handler) Manager() git.GitManager {
	return s.Board.Git
}

func (s *Handler) WarmRepoBrief(projectDir string) {
	s.Board.Repo.Warm(strings.TrimSpace(projectDir))
}

// WarmStatus refreshes shared status asynchronously.
func (s *Handler) WarmStatus(background *taskgroup.Group, ctx context.Context, dir string) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return
	}
	background.Go(ctx, func(ctx context.Context) {
		if _, err := s.Board.StatusCache.GetOrLoad(ctx, dir, false); err != nil {
			slog.DebugContext(ctx, "warm git status", "path", dir, "err", err)
		}
	})
}
