// Package gitrelations backs the root-database Git relations (git_commits,
// git_commit_files, git_refs, git_status) from internal/gitrepo and
// internal/gitstate for the actor's branch view.
package gitrelations

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
)

// Default work bounds for unbounded Git history scans.
const (
	DefaultMaxCommits         = 50000
	DefaultMaxCommitFilesWork = 2000
	DefaultMaxCommitFileRows  = 50000
	defaultCommandTimeout     = 15 * time.Second
)

// ErrWorkBudget reports that a Git relation scan exceeded its work budget.
// It wraps graph.ErrLimit so the SQL shell classifies it as BudgetExceeded
// with a narrowing hint.
var ErrWorkBudget = fmt.Errorf("git relation work budget exceeded: %w", graph.ErrLimit)

// GapReason identifies why a Git relation read was incomplete.
type GapReason string

const (
	ReasonShallowHistory    GapReason = "shallow_history"
	ReasonLedgerUnavailable GapReason = "ledger_unavailable"
)

// Gap records one typed incompleteness fact observed during a Git relation read.
type Gap struct {
	Reason  GapReason
	Subject string
	Count   int64
}

// CommandRunner executes one hermetic read-only Git command in dir and returns
// its stdout bytes, exit status, and launch error.
type CommandRunner func(ctx context.Context, dir string, args []string) (stdout []byte, exitCode int, err error)

// Config configures one root's lazy Git relation reader.
type Config struct {
	RootID             string
	RootDir            string
	PathVisible        func(relPath string) bool
	DraftPaths         func(ctx context.Context) (map[string]bool, error)
	MaxCommits         int
	MaxCommitFilesWork int
	MaxCommitFileRows  int
	RunGit             CommandRunner
}

// Reader serves git_commits, git_commit_files, git_refs, and git_status for one
// root. Construction performs no filesystem or Git work; discovery and Git
// execution occur only when a Git relation is read.
type Reader struct {
	cfg Config

	mu         sync.Mutex
	discovered bool
	repoState  gitstate.RepoState
	repo       gitrepo.Repo
	subPrefix  string
	lastGaps   []Gap
}

// NewReader constructs a lazy Git relation reader for one root.
func NewReader(cfg Config) *Reader {
	if cfg.MaxCommits <= 0 {
		cfg.MaxCommits = DefaultMaxCommits
	}
	if cfg.MaxCommitFilesWork <= 0 {
		cfg.MaxCommitFilesWork = DefaultMaxCommitFilesWork
	}
	if cfg.MaxCommitFileRows <= 0 {
		cfg.MaxCommitFileRows = DefaultMaxCommitFileRows
	}
	if cfg.RunGit == nil {
		cfg.RunGit = runHermeticGit
	}
	return &Reader{cfg: cfg}
}

// Bind wires all four Git relation readers onto r.
func (r *Reader) Bind(readers *recordrelations.Readers) {
	if readers == nil {
		return
	}
	readers.GitCommits = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.GitCommitsRow, error) {
		rows, gaps, err := r.Commits(ctx, req)
		r.recordGaps(gaps)
		return rows, err
	}
	readers.GitCommitFiles = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.GitCommitFilesRow, error) {
		rows, gaps, err := r.CommitFiles(ctx, req)
		r.recordGaps(gaps)
		return rows, err
	}
	readers.GitRefs = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.GitRefsRow, error) {
		rows, gaps, err := r.Refs(ctx, req)
		r.recordGaps(gaps)
		return rows, err
	}
	readers.GitStatus = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.GitStatusRow, error) {
		rows, gaps, err := r.Status(ctx, req)
		r.recordGaps(gaps)
		return rows, err
	}
}

// LastGaps returns a copy of the incompleteness gaps observed by the most
// recent Git relation read.
func (r *Reader) LastGaps() []Gap {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.lastGaps) == 0 {
		return nil
	}
	out := make([]Gap, len(r.lastGaps))
	copy(out, r.lastGaps)
	return out
}

func (r *Reader) recordGaps(gaps []Gap) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(gaps) == 0 {
		r.lastGaps = nil
		return
	}
	r.lastGaps = append([]Gap(nil), gaps...)
}

// IsRepository reports whether the configured root resides in a Git repository.
func (r *Reader) IsRepository() bool {
	state, _, _ := r.discover()
	return state != gitstate.RepoAbsent
}

func (r *Reader) discover() (gitstate.RepoState, gitrepo.Repo, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.discovered {
		return r.repoState, r.repo, r.subPrefix
	}
	r.discovered = true
	repo, ok := gitrepo.Discover(r.cfg.RootDir)
	if !ok {
		r.repoState = gitstate.RepoAbsent
		return r.repoState, r.repo, ""
	}
	r.repo = repo
	if repo.GitDir == "" || repo.CommonDir == "" {
		r.repoState = gitstate.RepoUnreadable
	} else {
		r.repoState = gitstate.RepoPresent
	}
	canonRoot := gitrepo.CanonicalDir(r.cfg.RootDir)
	if canonRoot != "" && repo.Root != "" && canonRoot != repo.Root {
		if rel, err := filepath.Rel(repo.Root, canonRoot); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			r.subPrefix = filepath.ToSlash(rel)
		}
	}
	return r.repoState, r.repo, r.subPrefix
}

func (r *Reader) matchesRootFilter(req recordrelations.Request) bool {
	if v, ok := req.Equal["root_id"]; ok {
		s, isStr := v.(string)
		if !isStr || s != r.cfg.RootID {
			return false
		}
	}
	return true
}

func (r *Reader) mapRepoPath(repoPath, subPrefix string) (string, bool) {
	clean := filepath.ToSlash(strings.TrimPrefix(repoPath, "./"))
	if subPrefix != "" {
		prefix := subPrefix + "/"
		if !strings.HasPrefix(clean, prefix) {
			return "", false
		}
		clean = strings.TrimPrefix(clean, prefix)
	}
	if clean == "" || clean == "." || !fs.ValidPath(clean) || strings.Contains(clean, "\\") {
		return "", false
	}
	if r.cfg.PathVisible != nil && !r.cfg.PathVisible(clean) {
		return "", false
	}
	return clean, true
}

func (r *Reader) shallowGaps(ctx context.Context, state gitstate.RepoState, repo gitrepo.Repo) []Gap {
	if state == gitstate.RepoUnreadable {
		return []Gap{{Reason: ReasonLedgerUnavailable, Subject: r.cfg.RootID, Count: 1}}
	}
	if isShallowRepo(ctx, r.cfg.RunGit, repo) {
		return []Gap{{Reason: ReasonShallowHistory, Subject: r.cfg.RootID, Count: 1}}
	}
	return nil
}

func isShallowRepo(ctx context.Context, run CommandRunner, repo gitrepo.Repo) bool {
	for _, dir := range []string{repo.GitDir, repo.CommonDir} {
		if dir == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, "shallow")); err == nil {
			return true
		}
	}
	if repo.Root == "" || run == nil {
		return false
	}
	if repo.GitDir != "" && repo.CommonDir != "" {
		return false
	}
	out, code, err := run(ctx, repo.Root, []string{"rev-parse", "--is-shallow-repository"})
	return err == nil && code == 0 && strings.TrimSpace(string(out)) == "true"
}

func runHermeticGit(ctx context.Context, dir string, args []string) ([]byte, int, error) {
	var stdout bytes.Buffer
	opts := gitexec.Opts{
		Profile:     gitexec.ProfileHermetic,
		Offline:     true,
		Timeout:     defaultCommandTimeout,
		ExtraConfig: []string{"color.ui=false", "core.quotePath=false"},
	}
	_, code, err := gitexec.RunTo(ctx, dir, args, opts, &stdout)
	if err != nil {
		return nil, code, err
	}
	return stdout.Bytes(), code, nil
}

func isSafeObjectID(s string) bool {
	if len(s) < 4 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func (r *Reader) observeState(ctx context.Context, state gitstate.RepoState, repo gitrepo.Repo) gitstate.State {
	out := gitstate.State{Repo: state}
	if state != gitstate.RepoPresent {
		return out
	}
	shaBytes, code, err := r.cfg.RunGit(ctx, repo.Root, []string{"rev-parse", "--verify", "--quiet", "HEAD"})
	if err != nil || code != 0 {
		return out
	}
	out.HeadCommit = strings.TrimSpace(string(shaBytes))
	refBytes, code, err := r.cfg.RunGit(ctx, repo.Root, []string{"symbolic-ref", "--quiet", "--short", "HEAD"})
	if err == nil && code == 0 {
		out.HeadRef = strings.TrimSpace(string(refBytes))
	}
	return out
}

func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
