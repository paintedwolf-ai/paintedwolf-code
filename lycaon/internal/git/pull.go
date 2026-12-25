package git

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/gitargv"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitlease"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/policycode"
)

// Reasons a pull has nothing it may take.
const (
	PullDetachedHead       = "pull_detached_head"
	PullWithoutUpstream    = "pull_without_upstream"
	PullUpstreamMissing    = "pull_upstream_missing"
	PullRemoteWithoutRef   = "pull_remote_without_branch"
	PullSeveralBranches    = "pull_several_branches"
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
	repo, ok := gitrepo.Discover(dir)
	if !ok {
		return PullSource{}, ErrNotRepository
	}
	raw, err := os.ReadFile(filepath.Join(repo.GitDir, "FETCH_HEAD"))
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

// PullRequest is a person's pull. Remote and Ref name another source than the
// upstream; Join is their answer when both sides have commits.
type PullRequest struct {
	Remote, Ref string
	Join        PullJoin
}

// Pull pulls into the checkout branch from its upstream.
func (m *Manager) Pull(ctx context.Context, projectDir string) error {
	return m.PullRef(ctx, projectDir, PullRequest{})
}

// PullRef pulls into the checkout branch from its upstream or from the named
// remote and ref.
func (m *Manager) PullRef(ctx context.Context, projectDir string, req PullRequest) error {
	operands, err := remoteOperands(req.Remote, req.Ref)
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
		return pullFailed(diagnostics)
	}
	operation, err := m.PlanPull(ctx, dir, source, operands, PullOptions{Join: req.Join})
	if err != nil {
		return err
	}
	return joinPull(ctx, dir, req.Remote, operation)
}
