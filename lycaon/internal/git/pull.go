package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/gitargv"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitlease"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/repochange"
)

// Reasons a pull has nothing it may take.
const (
	PullDetachedHead       = "pull_detached_head"
	PullWithoutUpstream    = "pull_without_upstream"
	PullUpstreamMissing    = "pull_upstream_missing"
	PullRemoteWithoutRef   = "pull_remote_without_branch"
	PullSeveralBranches    = "pull_several_branches"
	PullBranchesDiverged   = "pull_branches_diverged"
	pullFetchHeadMalformed = "pull_fetch_head_malformed"
)

// PullRefusal is a pull that took nothing although its fetch succeeded.
type PullRefusal struct {
	Reason string
	Upstream
	// NamedRemote is the remote a command named without a branch.
	NamedRemote string
	// Mode is how the refused pull was to join, for the commands named instead.
	Mode PullMode
}

func (e *PullRefusal) Error() string         { return "Git pull took nothing: " + e.Reason }
func (e *PullRefusal) Code() policycode.Code { return policycode.GitPullNothingTaken }

// Data are the facts the refusal's copy is written from.
func (e *PullRefusal) Data() map[string]any {
	command := "git pull" + e.Mode.flag()
	remote := e.Remote
	if remote == "." {
		// Git's name for this repository, when the upstream is a local branch.
		remote = ""
	}
	data := map[string]any{
		"reason": e.Reason, "git_pull_command": command, "git_pull_branch": e.Branch, "git_pull_remote": remote, "git_pull_named_remote": e.NamedRemote,
	}
	switch {
	case e.Reason == PullUpstreamMissing:
		data["git_pull_upstream"] = strings.Join(e.Branches, ", ")
	case e.Reason == PullSeveralBranches && e.NamedRemote == "":
		var commands []string
		for _, branch := range e.Branches {
			commands = append(commands, command+" "+e.Remote+" "+branch)
		}
		data["git_pull_commands"] = commands
	}
	return data
}

// PullSource is the one commit a pull's fetch marked for merging.
type PullSource struct {
	Commit string
	// Label is Git's own description, such as "branch 'main' of <url>".
	Label string
	// newTag marks an annotated tag this repository does not have yet.
	newTag bool
}

// PullMode is how a pull joins what it fetched to the current branch.
type PullMode int

const (
	PullMerge PullMode = iota
	PullFastForward
	PullRebase
)

func (m PullMode) flag() string {
	switch m {
	case PullFastForward:
		return " --ff-only"
	case PullRebase:
		return " --rebase"
	case PullMerge:
	}
	return ""
}

// Operation joins the source to the current branch and records it as a pull.
func (s PullSource) Operation(mode PullMode) OperationRequest {
	if mode == PullRebase {
		return OperationRequest{Kind: "rebase", Ref: s.Commit, Pull: true}
	}
	req := OperationRequest{Kind: "merge", Mode: "ff", Ref: s.Commit, Message: "Merge " + s.Label, Pull: true}
	switch {
	case mode == PullFastForward:
		req.Mode = "ff_only"
	case s.newTag:
		// Git records such a tag in a merge commit rather than moving past it.
		req.Mode = "no_ff"
	}
	return req
}

func pullReflogAction(req OperationRequest) string {
	switch {
	case req.Kind == "rebase":
		return "pull --rebase"
	case req.Mode == "ff_only":
		return "pull --ff-only"
	}
	return "pull"
}

// FetchPull runs a pull's fetch and returns the commit it marked for merging.
// Operands are Git's own: none for the upstream, or REMOTE and a refspec. When
// the fetch fails, its diagnostics and exit code are the answer.
func (m *Manager) FetchPull(ctx context.Context, dir string, operands []string, quiet bool, stdout io.Writer) (PullSource, []byte, int, error) {
	release, err := gitlease.Repository(ctx, dir)
	if err != nil {
		return PullSource{}, nil, -1, err
	}
	defer release()
	return fetchPull(ctx, dir, operands, quiet, stdout)
}

// fetchPull needs the repository lease: the next fetch replaces FETCH_HEAD.
func fetchPull(ctx context.Context, dir string, operands []string, quiet bool, stdout io.Writer) (PullSource, []byte, int, error) {
	args := []string{"fetch"}
	if quiet {
		args = append(args, "--quiet")
	}
	args = append(append(args, gitargv.EndOfOptions), operands...)
	diagnostics, code, err := runNetworkCommand(ctx, dir, args, stdout)
	if err != nil || code != 0 {
		return PullSource{}, diagnostics, code, err
	}
	source, err := markedForMerge(ctx, dir, operands)
	return source, diagnostics, code, err
}

// markedForMerge reads FETCH_HEAD, whose lines are "<oid>\t<mark>\t<label>".
// The name FETCH_HEAD resolves to its first line, marked or not.
func markedForMerge(ctx context.Context, dir string, operands []string) (PullSource, error) {
	repo, err := gitrepo.Discover(dir)
	if errors.Is(err, gitrepo.ErrNotRepository) {
		return PullSource{}, ErrNotRepository
	}
	if err != nil {
		return PullSource{}, err
	}
	raw, err := gitrepo.File(filepath.Join(repo.GitDir, "FETCH_HEAD")).Read(gitrepo.MaxConfigBytes)
	if err != nil && !os.IsNotExist(err) {
		return PullSource{}, fmt.Errorf("read what the fetch marked for merging: %w", err)
	}
	var marked []PullSource
	for line := range strings.Lines(string(raw)) {
		fields := strings.SplitN(strings.TrimSuffix(line, "\n"), "\t", 3)
		if len(fields) != 3 || !validObjectID(fields[0]) {
			return PullSource{}, operationRefusal(pullFetchHeadMalformed)
		}
		if fields[1] == "" {
			marked = append(marked, PullSource{Commit: fields[0], Label: fields[2]})
		}
	}
	switch len(marked) {
	case 0:
		return PullSource{}, pullRefusal(ctx, dir, operands, false)
	case 1:
		source := marked[0]
		object := source.Commit
		if source.Commit, err = resolveCommit(ctx, dir, object); err != nil || source.Commit == object {
			return source, err
		}
		known, err := restoreGit(ctx, dir, hermeticOpts(0), "for-each-ref", "--points-at="+object, "--format=%(objectname)", "refs/tags/")
		source.newTag = !strings.Contains(string(known), object)
		return source, err
	}
	return PullSource{}, pullRefusal(ctx, dir, operands, true)
}

// pullRefusal says why the marked branches are not the one a pull may take.
func pullRefusal(ctx context.Context, dir string, operands []string, several bool) error {
	up, err := currentUpstream(ctx, dir)
	if err != nil {
		return err
	}
	refusal := &PullRefusal{Upstream: up}
	switch {
	case several:
		refusal.Reason = PullSeveralBranches
		if len(operands) > 0 {
			refusal.NamedRemote = operands[0]
		}
	case len(operands) > 1, len(operands) == 1 && (len(up.Branches) == 0 || operands[0] != up.Remote):
		refusal.Reason, refusal.NamedRemote = PullRemoteWithoutRef, operands[0]
	case up.Branch == "":
		refusal.Reason = PullDetachedHead
	case len(up.Branches) == 0:
		refusal.Reason = PullWithoutUpstream
	default:
		refusal.Reason = PullUpstreamMissing
	}
	return refusal
}

// Upstream is the current branch and what its configuration pulls from. A
// detached HEAD has neither.
type Upstream struct {
	Branch, Remote string
	// Branches are the remote's branch names, without refs/heads/.
	Branches []string
}

func currentUpstream(ctx context.Context, dir string) (Upstream, error) {
	branch, err := ReadBranch(dir)
	if err != nil || branch == "" {
		return Upstream{}, err
	}
	up := Upstream{Branch: branch}
	remotes, err := configValues(ctx, dir, "branch."+branch+".remote")
	if err != nil {
		return Upstream{}, err
	}
	if len(remotes) > 0 {
		up.Remote = remotes[len(remotes)-1]
	}
	merges, err := configValues(ctx, dir, "branch."+branch+".merge")
	for _, ref := range merges {
		up.Branches = append(up.Branches, strings.TrimPrefix(ref, "refs/heads/"))
	}
	return up, err
}

func configValues(ctx context.Context, dir, key string) ([]string, error) {
	out, code, err := gitexec.Run(ctx, dir, []string{"config", "-z", "--get-all", key}, hermeticOpts(0))
	if err != nil {
		return nil, err
	}
	// Exit 1 means the key is not set.
	if code == 1 {
		return nil, nil
	}
	if code != 0 {
		return nil, fmt.Errorf("read %s: %s", key, bytes.TrimSpace(out))
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"), nil
}

// Pull fast-forwards the current branch from its upstream.
func (m *Manager) Pull(ctx context.Context, projectDir string) error {
	return m.PullRef(ctx, projectDir, "", "")
}

// PullRef fast-forwards the checkout branch from its upstream or an explicit remote/ref.
func (m *Manager) PullRef(ctx context.Context, projectDir, remote, ref string) error {
	operands, err := remoteOperands(remote, ref)
	if err != nil {
		return err
	}
	dir, err := repositoryProjectDir(projectDir)
	if err != nil {
		return err
	}
	release, err := gitlease.Repository(ctx, dir)
	if err != nil {
		return err
	}
	defer release()
	if err := checkLockedVerify(ctx); err != nil {
		return err
	}
	source, diagnostics, code, err := fetchPull(ctx, dir, operands, false, io.Discard)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("git fetch failed: %s", bytes.TrimSpace(diagnostics))
	}
	state, err := readRepositoryMetadata(ctx, dir)
	if err != nil {
		return err
	}
	moves, err := m.fastForwards(ctx, dir, state.Head, source.Commit)
	if err != nil || !moves {
		return err
	}
	if err := fetchLargeFiles(ctx, dir, operands, state.Head, source.Commit); err != nil {
		return err
	}
	plan, err := planOperation(ctx, dir, source.Operation(PullFastForward))
	if err != nil {
		return err
	}
	// The plan's own options leave large files as pointers for a review.
	opts := hermeticOpts(0)
	opts.ReflogAction = plan.opts.ReflogAction
	writes, err := switchWrites(ctx, dir, source.Commit)
	if err != nil {
		return err
	}
	if err := refuseReplacingIgnored(ctx, dir, writes); err != nil {
		return err
	}
	effect, finish, err := gitstate.BeginMutation(ctx, dir, nil)
	if err != nil {
		return err
	}
	defer finish()
	out, code, err := gitexec.Change(effect, dir, plan.args, opts)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("git pull failed: %s", bytes.TrimSpace(out))
	}
	notifyRepoChange(effect, dir, repochange.HeadMoved)
	return nil
}

// fastForwards reports whether the pull moves the branch: not when head already
// holds commit. A diverged branch is refused before anything is fetched for it.
func (m *Manager) fastForwards(ctx context.Context, dir, head, commit string) (bool, error) {
	if head == "" {
		return true, nil
	}
	if held, err := m.IsAncestor(ctx, dir, commit, head); held || err != nil {
		return false, err
	}
	if behind, err := m.IsAncestor(ctx, dir, head, commit); behind || err != nil {
		return behind, err
	}
	up, err := currentUpstream(ctx, dir)
	if err != nil {
		return false, err
	}
	return false, &PullRefusal{Reason: PullBranchesDiverged, Upstream: up, Mode: PullFastForward}
}

// maxLargeFileFilter keeps one path filter under the platforms' limit for a
// single argument.
const maxLargeFileFilter = 64 << 10

// fetchLargeFiles brings the Git LFS content that moving from head to commit will write,
// so the move itself never waits for the remote.
func fetchLargeFiles(ctx context.Context, dir string, operands []string, head, commit string) error {
	paths, err := largeFilePaths(ctx, dir, head, commit)
	if err != nil || len(paths) == 0 {
		return err
	}
	var remote string
	if len(operands) > 0 {
		remote = operands[0]
	} else {
		up, err := currentUpstream(ctx, dir)
		if err != nil {
			return err
		}
		remote = up.Remote
	}
	urls, err := gitexec.ResolveRemoteURLs(ctx, dir, gitexec.RemoteIntent{Remote: remote})
	if err != nil {
		return err
	}
	for len(paths) > 0 {
		filter := lfsLiteral(paths[0])
		paths = paths[1:]
		for len(paths) > 0 && len(filter)+len(paths[0]) < maxLargeFileFilter {
			filter += "," + lfsLiteral(paths[0])
			paths = paths[1:]
		}
		out, code, err := gitexec.RunLFS(ctx, dir, []string{"fetch", "--include=" + filter, remote, commit}, networkOpts(urls[0], NetworkCommandTimeout))
		if errors.Is(err, os.ErrNotExist) {
			// Without the helper Git writes pointers and contacts nothing.
			return nil
		}
		if err != nil {
			return err
		}
		if code != 0 {
			return fmt.Errorf("fetch large files: %s", bytes.TrimSpace(out))
		}
	}
	return nil
}

// lfsLiteral makes a path a filter for itself; a comma separates filters and
// has no escape, so it matches as any one character.
func lfsLiteral(path string) string {
	return "/" + strings.NewReplacer(",", "?", "*", "?", "[", "?", "]", "?", "\\", "?").Replace(path)
}

// largeFilePaths are the Git LFS files that differ between head and commit.
func largeFilePaths(ctx context.Context, dir, head, commit string) ([]string, error) {
	args := []string{"diff-tree", "-r", "--name-only", "--no-renames", "--diff-filter=d", "-z", head, commit, "--"}
	if head == "" {
		args = []string{"ls-tree", "-r", "--name-only", "-z", commit}
	}
	changed, err := gitPaths(ctx, dir, args...)
	if err != nil || len(changed) == 0 {
		return nil, err
	}
	opts := hermeticOpts(0)
	opts.Input = []byte(strings.Join(changed, "\x00") + "\x00")
	var large, record []string
	err = gitexec.RunRecords(ctx, dir, []string{"check-attr", "--source=" + commit, "--stdin", "-z", "filter"}, opts, func(raw []byte) error {
		// Records come in threes: path, attribute, value.
		if record = append(record, string(raw)); len(record) == 3 {
			if record[2] == "lfs" {
				large = append(large, record[0])
			}
			record = record[:0]
		}
		return nil
	})
	return large, err
}
