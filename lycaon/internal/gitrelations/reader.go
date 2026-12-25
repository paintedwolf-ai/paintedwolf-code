// Package gitrelations backs the root-database Git relations (git_commits,
// git_commit_files, git_refs, git_status) from internal/gitrepo and
// internal/gitstate for the actor's branch view.
package gitrelations

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
)

// Default work bounds for Git relation acquisition.
const (
	DefaultMaxCommits         = 50000
	DefaultMaxCommitFilesWork = 2000
	DefaultMaxCommitFileRows  = 50000
	DefaultMaxRefs            = 50000
	DefaultMaxStatusEntries   = 50000
	DefaultMaxOutputBytes     = 16 << 20
	defaultCommandTimeout     = 15 * time.Second
)

// ErrWorkBudget reports that a Git relation scan exceeded its work or output
// budget. It wraps graph.ErrLimit so the SQL shell classifies it as
// BudgetExceeded. A WorkLimitError around it names the filters that help.
var ErrWorkBudget = fmt.Errorf("git relation work budget exceeded: %w", graph.ErrLimit)

// CommandRunner executes one hermetic read-only Git command in dir, streaming
// stdout to dst while respecting ctx cancellation.
type CommandRunner func(ctx context.Context, dir string, args []string, dst io.Writer) (exitCode int, err error)

// Config configures one root's lazy Git relation reader.
type Config struct {
	RootID             string
	RootDir            string
	BranchRef          string
	ViewUnavailable    bool
	PathVisible        func(relPath string) bool
	DraftPaths         func(ctx context.Context) (map[string]bool, error)
	MaxCommits         int
	MaxCommitFilesWork int
	MaxCommitFileRows  int
	MaxRefs            int
	MaxStatusEntries   int
	MaxOutputBytes     int64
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
	statement  statementWork
}

// statementWork is what one SQL statement shares across its reads: the tip they
// all answer from, and the work they have done together.
type statementWork struct {
	scope       *recordrelations.StatementScope
	view        actorView
	viewed      bool
	commits     int
	commitFiles int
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
	if cfg.MaxRefs <= 0 {
		cfg.MaxRefs = DefaultMaxRefs
	}
	if cfg.MaxStatusEntries <= 0 {
		cfg.MaxStatusEntries = DefaultMaxStatusEntries
	}
	if cfg.MaxOutputBytes <= 0 {
		cfg.MaxOutputBytes = DefaultMaxOutputBytes
	}
	if cfg.RunGit == nil {
		cfg.RunGit = runHermeticGit(cfg.MaxOutputBytes)
	}
	return &Reader{cfg: cfg}
}

// Bind wires all four Git relation readers onto r with per-read completeness.
func (r *Reader) Bind(readers *recordrelations.Readers) {
	if readers == nil {
		return
	}
	readers.GitCommits = narrowable("git_commits", r.Commits, "sha")
	readers.GitCommitFiles = narrowable("git_commit_files", r.CommitFiles, "sha", "path")
	readers.GitRefs = narrowable("git_refs", r.Refs, "name")
	// Status names its own filter: Git lists every changed path whatever the
	// filter, so only the limit on rows is one that a filter avoids.
	readers.GitStatus = r.Status
}

// narrowable names the filters that let read finish within its work limit.
func narrowable[R any](relation recordrelations.Name, read func(context.Context, recordrelations.Request) ([]R, []recordrelations.Incomplete, error), columns ...string) func(context.Context, recordrelations.Request) ([]R, []recordrelations.Incomplete, error) {
	return func(ctx context.Context, req recordrelations.Request) ([]R, []recordrelations.Incomplete, error) {
		rows, gaps, err := read(ctx, req)
		if errors.Is(err, ErrWorkBudget) {
			err = workLimit(relation, req, columns...)
		}
		return rows, gaps, err
	}
}

func workLimit(relation recordrelations.Name, req recordrelations.Request, columns ...string) error {
	columns = slices.DeleteFunc(slices.Clone(columns), func(column string) bool { _, filtered := req.Equal[column]; return filtered })
	return &recordrelations.WorkLimitError{Relation: relation, NarrowBy: columns, Err: ErrWorkBudget}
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

func (r *Reader) toRepoPath(relPath, subPrefix string) (string, bool) {
	if relPath == "" || relPath == "." || !fs.ValidPath(relPath) || strings.Contains(relPath, "\\") {
		return "", false
	}
	if r.cfg.PathVisible != nil && !r.cfg.PathVisible(relPath) {
		return "", false
	}
	if subPrefix != "" {
		return subPrefix + "/" + relPath, true
	}
	return relPath, true
}

// scoped gives a read made outside a statement a scope of its own.
func scoped(ctx context.Context) context.Context {
	if recordrelations.StatementScopeFrom(ctx) != nil {
		return ctx
	}
	return recordrelations.WithStatementScope(ctx)
}

// inStatement runs use on the statement's shared work.
func (r *Reader) inStatement(ctx context.Context, use func(*statementWork) error) error {
	scope := recordrelations.StatementScopeFrom(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.statement.scope != scope {
		r.statement = statementWork{scope: scope}
	}
	return use(&r.statement)
}

// chargeCommit counts one commit inspected on its own.
func (r *Reader) chargeCommit(ctx context.Context) error {
	return r.inStatement(ctx, func(w *statementWork) error {
		w.commits++
		if w.commits > r.cfg.MaxCommitFilesWork {
			return ErrWorkBudget
		}
		return nil
	})
}

// chargeCommitFiles counts rows one commit added.
func (r *Reader) chargeCommitFiles(ctx context.Context, rows int) error {
	return r.inStatement(ctx, func(w *statementWork) error {
		w.commitFiles += rows
		if w.commitFiles > r.cfg.MaxCommitFileRows {
			return ErrWorkBudget
		}
		return nil
	})
}

// unlisted reports paths left out because this host cannot name them.
func (r *Reader) unlisted(gaps []recordrelations.Incomplete, count int64) []recordrelations.Incomplete {
	if count == 0 {
		return gaps
	}
	return append(gaps, recordrelations.Incomplete{
		Reason: recordrelations.ReasonLedgerUnavailable, Subject: r.cfg.RootID, Count: count,
	})
}

func unnameable(repoPath, subPrefix string) bool {
	return strings.Contains(repoPath, "\\") && (subPrefix == "" || strings.HasPrefix(repoPath, subPrefix+"/"))
}

type actorView struct {
	state      gitstate.State
	tipSHA     string
	headRef    string // full ref name when attached (e.g. refs/heads/main)
	detached   bool
	unborn     bool
	unreadable bool
}

// resolveView returns the actor's branch view, resolved once per statement so
// that every relation the statement joins answers from one tip.
func (r *Reader) resolveView(ctx context.Context, state gitstate.RepoState, repo gitrepo.Repo) (actorView, error) {
	var view actorView
	err := r.inStatement(ctx, func(w *statementWork) error {
		if !w.viewed {
			resolved, err := r.readView(ctx, state, repo)
			if err != nil {
				return err
			}
			w.view, w.viewed = resolved, true
		}
		view = w.view
		return nil
	})
	return view, err
}

// readView reads the branch view from Git, preserving cancellation, budget
// stops, unborn branches, detached HEAD, and failures.
func (r *Reader) readView(ctx context.Context, state gitstate.RepoState, repo gitrepo.Repo) (actorView, error) {
	view := actorView{state: gitstate.State{Repo: state}}
	if r.cfg.ViewUnavailable {
		view.unreadable = true
		return view, nil
	}
	if state != gitstate.RepoPresent {
		view.unreadable = state == gitstate.RepoUnreadable
		return view, nil
	}

	target := "HEAD"
	if r.cfg.BranchRef != "" {
		target = r.cfg.BranchRef
		if strings.HasPrefix(target, "refs/") {
			view.headRef = target
		}
	}

	shaBytes, code, err := r.runBounded(ctx, repo.Root, []string{"rev-parse", "--verify", "--quiet", target + "^{commit}"})
	if err != nil {
		if isFatalError(ctx, err) {
			return view, err
		}
		view.unreadable = true
		return view, nil
	}
	if code != 0 {
		// Distinguish an unborn branch (HEAD points to a ref with no commits yet)
		// from a broken/unreadable repository.
		if r.cfg.BranchRef == "" {
			symBytes, symCode, symErr := r.runBounded(ctx, repo.Root, []string{"symbolic-ref", "--quiet", "HEAD"})
			if symErr != nil {
				if isFatalError(ctx, symErr) {
					return view, symErr
				}
				view.unreadable = true
				return view, nil
			}
			if symCode == 0 && strings.TrimSpace(string(symBytes)) != "" {
				view.unborn = true
				view.headRef = strings.TrimSpace(string(symBytes))
				view.state.HeadRef = strings.TrimPrefix(view.headRef, "refs/heads/")
				return view, nil
			}
		} else {
			// Configured branch ref does not exist in this repository yet.
			view.unborn = true
			return view, nil
		}
		view.unreadable = true
		return view, nil
	}

	tip := strings.TrimSpace(string(shaBytes))
	if !isCanonicalHex(tip) {
		view.unreadable = true
		return view, nil
	}
	view.tipSHA = tip
	view.state.HeadCommit = tip

	if r.cfg.BranchRef == "" {
		symBytes, symCode, symErr := r.runBounded(ctx, repo.Root, []string{"symbolic-ref", "--quiet", "HEAD"})
		if symErr != nil {
			if isFatalError(ctx, symErr) {
				return view, symErr
			}
			view.unreadable = true
			return view, nil
		}
		if symCode == 0 {
			view.headRef = strings.TrimSpace(string(symBytes))
			view.state.HeadRef = strings.TrimPrefix(view.headRef, "refs/heads/")
		} else {
			view.detached = true
		}
	} else if view.headRef != "" {
		view.state.HeadRef = strings.TrimPrefix(view.headRef, "refs/heads/")
	} else {
		view.detached = true
	}
	return view, nil
}

// isReachableFrom checks whether canonical SHA is reachable from tipSHA in the
// actor's view so filtered SHA lookups preserve exact parity with a full scan.
func (r *Reader) isReachableFrom(ctx context.Context, repoRoot, sha, tipSHA string) (reachable bool, unreadable bool, err error) {
	if sha == tipSHA {
		return true, false, nil
	}
	_, code, runErr := r.runBounded(ctx, repoRoot, []string{"merge-base", "--is-ancestor", sha, tipSHA})
	if runErr != nil {
		if isFatalError(ctx, runErr) {
			return false, false, runErr
		}
		return false, true, nil
	}
	switch code {
	case 0:
		return true, false, nil
	case 1, 128:
		return false, false, nil
	default:
		return false, true, nil
	}
}

func (r *Reader) shallowGaps(ctx context.Context, state gitstate.RepoState, repo gitrepo.Repo) ([]recordrelations.Incomplete, error) {
	if state == gitstate.RepoUnreadable {
		return []recordrelations.Incomplete{{
			Reason:  recordrelations.ReasonLedgerUnavailable,
			Subject: r.cfg.RootID,
			Count:   1,
		}}, nil
	}
	shallow, unreadable, err := r.isShallowRepo(ctx, repo)
	if err != nil {
		return nil, err
	}
	if unreadable {
		return []recordrelations.Incomplete{{
			Reason:  recordrelations.ReasonLedgerUnavailable,
			Subject: r.cfg.RootID,
			Count:   1,
		}}, nil
	}
	if shallow {
		return []recordrelations.Incomplete{{
			Reason:  recordrelations.ReasonShallowHistory,
			Subject: r.cfg.RootID,
			Count:   1,
		}}, nil
	}
	return nil, nil
}

func (r *Reader) isShallowRepo(ctx context.Context, repo gitrepo.Repo) (shallow bool, unreadable bool, err error) {
	for _, dir := range []string{repo.GitDir, repo.CommonDir} {
		if dir == "" {
			continue
		}
		_, statErr := os.Stat(filepath.Join(dir, "shallow"))
		if statErr == nil {
			return true, false, nil
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return false, true, nil
		}
	}
	if repo.Root == "" || (repo.GitDir != "" && repo.CommonDir != "") {
		return false, false, nil
	}
	out, code, runErr := r.runBounded(ctx, repo.Root, []string{"rev-parse", "--is-shallow-repository"})
	if runErr != nil {
		if isFatalError(ctx, runErr) {
			return false, false, runErr
		}
		return false, true, nil
	}
	if code != 0 {
		return false, true, nil
	}
	return strings.TrimSpace(string(out)) == "true", false, nil
}

// boundedBuffer enforces a hard byte cap during command acquisition and cancels
// the child context immediately if a command tries to stream beyond limit.
type boundedBuffer struct {
	buf      bytes.Buffer
	limit    int64
	written  int64
	exceeded bool
	cancel   context.CancelFunc
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.exceeded {
		return 0, ErrWorkBudget
	}
	if room := b.limit - b.written; int64(len(p)) > room {
		b.exceeded = true
		_, _ = b.buf.Write(p[:room])
		if b.cancel != nil {
			b.cancel()
		}
		return 0, ErrWorkBudget
	}
	n, err := b.buf.Write(p)
	b.written += int64(n)
	return n, err
}

// runBounded returns the whole output of one Git command, or none of it.
func (r *Reader) runBounded(ctx context.Context, dir string, args []string) ([]byte, int, error) {
	out, code, err := r.runPrefix(ctx, dir, args)
	if err != nil {
		return nil, code, err
	}
	return out, code, nil
}

// runPrefix also returns what a command had written when it met a limit.
func (r *Reader) runPrefix(ctx context.Context, dir string, args []string) ([]byte, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, -1, err
	}
	childCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	dst := &boundedBuffer{limit: r.cfg.MaxOutputBytes, cancel: cancel}
	code, err := r.cfg.RunGit(childCtx, dir, args, dst)
	switch {
	case ctx.Err() != nil && (err != nil || dst.exceeded):
		return nil, -1, ctx.Err()
	case dst.exceeded || errors.Is(err, ErrWorkBudget):
		return dst.buf.Bytes(), -1, ErrWorkBudget
	case err != nil:
		return dst.buf.Bytes(), code, err
	}
	return dst.buf.Bytes(), code, nil
}

func runHermeticGit(maxOutput int64) CommandRunner {
	return func(ctx context.Context, dir string, args []string, dst io.Writer) (int, error) {
		ctx = gitexec.WithHostPurpose(ctx, "git_relations")
		opts := gitexec.Opts{
			Profile: gitexec.ProfileHermetic,
			Offline: true,
			Timeout: defaultCommandTimeout,
			// Room for messages, so the reader's own bound decides.
			MaxOutput:   maxOutput + 64<<10,
			ExtraConfig: []string{"color.ui=false", "core.quotePath=false"},
		}
		_, code, err := gitexec.RunTo(ctx, dir, args, opts, dst)
		return code, err
	}
}

func isCanonicalHex(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isFatalError(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrWorkBudget) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil
}
