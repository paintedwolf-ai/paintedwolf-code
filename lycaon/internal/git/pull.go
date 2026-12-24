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
	"github.com/lycaon/lycaon/internal/repochange"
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

// PullSource is the one commit a pull's fetch marked for merging.
type PullSource struct {
	Commit string
	// Label is Git's own description, such as "branch 'main' of <url>".
	Label string
}

// PullMode is how a pull joins what it fetched to the current branch.
type PullMode int

const (
	PullMerge PullMode = iota
	PullFastForward
	PullRebase
)

// Operation joins the source to the current branch and records it as a pull.
func (s PullSource) Operation(mode PullMode) OperationRequest {
	if mode == PullRebase {
		return OperationRequest{Kind: "rebase", Ref: s.Commit, Pull: true}
	}
	req := OperationRequest{Kind: "merge", Mode: "ff", Ref: s.Commit, Message: "Merge " + s.Label, Pull: true}
	if mode == PullFastForward {
		req.Mode = "ff_only"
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
		reason, err := nothingMarkedReason(ctx, dir, operands)
		if err != nil {
			return PullSource{}, err
		}
		return PullSource{}, operationRefusal(reason)
	case 1:
		source := marked[0]
		source.Commit, err = resolveCommit(ctx, dir, source.Commit)
		return source, err
	}
	return PullSource{}, operationRefusal(PullSeveralBranches)
}

func nothingMarkedReason(ctx context.Context, dir string, operands []string) (string, error) {
	branch, remote, merge, err := currentUpstream(ctx, dir)
	switch {
	case err != nil:
		return "", err
	case len(operands) > 1, len(operands) == 1 && (merge == "" || operands[0] != remote):
		return PullRemoteWithoutRef, nil
	case branch == "":
		return PullDetachedHead, nil
	case merge == "":
		return PullWithoutUpstream, nil
	}
	return PullUpstreamMissing, nil
}

// currentUpstream reads the current branch and the upstream configured for it;
// a detached HEAD has neither.
func currentUpstream(ctx context.Context, dir string) (branch, remote, merge string, err error) {
	branch, err = ReadBranch(dir)
	if err != nil || branch == "" {
		return "", "", "", err
	}
	values := [2]string{}
	for i, key := range []string{"remote", "merge"} {
		out, code, err := gitexec.Run(ctx, dir, []string{"config", "--get", "branch." + branch + "." + key}, hermeticOpts(0))
		if err != nil {
			return "", "", "", err
		}
		// Exit 1 means the key is not set.
		if code > 1 {
			return "", "", "", fmt.Errorf("read the upstream of %s: %s", branch, bytes.TrimSpace(out))
		}
		if code == 0 {
			values[i] = strings.TrimSpace(string(out))
		}
	}
	return branch, values[0], values[1], nil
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
	if err := fetchLargeFiles(ctx, dir, operands, source.Commit); err != nil {
		return err
	}
	plan, err := planOperation(ctx, dir, source.Operation(PullFastForward))
	if err != nil {
		return err
	}
	// The plan's own options leave large files as pointers for a review.
	opts := hermeticOpts(0)
	opts.ReflogAction = plan.opts.ReflogAction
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

// maxLargeFileFilter keeps one path filter under the platforms' limit for a
// single argument.
const maxLargeFileFilter = 64 << 10

// fetchLargeFiles brings the Git LFS content that moving to commit will write,
// so the move itself never waits for the remote.
func fetchLargeFiles(ctx context.Context, dir string, operands []string, commit string) error {
	paths, err := largeFilePaths(ctx, dir, commit)
	if err != nil || len(paths) == 0 {
		return err
	}
	remote := ""
	if len(operands) > 0 {
		remote = operands[0]
	} else if _, remote, _, err = currentUpstream(ctx, dir); err != nil {
		return err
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

// largeFilePaths are the Git LFS files that differ between HEAD and commit.
func largeFilePaths(ctx context.Context, dir, commit string) ([]string, error) {
	state, err := readRepositoryMetadata(ctx, dir)
	if err != nil {
		return nil, err
	}
	args := []string{"diff-tree", "-r", "--name-only", "--no-renames", "--diff-filter=d", "-z", state.Head, commit, "--"}
	if state.Head == "" {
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
