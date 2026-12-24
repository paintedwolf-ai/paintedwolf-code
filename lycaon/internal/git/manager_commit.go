package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitlease"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/repochange"
)

// GitCommitOpts selects the message, content, signing, and whether to replace HEAD.
type GitCommitOpts struct {
	Message string
	// Paths limits the commit to these files; empty means every change.
	Paths []string
	// StagedOnly takes content from the index instead of the work tree.
	StagedOnly bool
	Amend      bool
	// Sign explicitly requests a cryptographic commit signature using the
	// user's configured signing identity. Defaults to false (unsigned).
	Sign bool
	// IdentityName and IdentityEmail, when set, replace the resolved author
	// and committer fields.
	IdentityName, IdentityEmail string
}

// Commit stages paths and creates or amends a commit.
func (m *gitCommitManager) Commit(ctx context.Context, projectDir string, opts GitCommitOpts) (hash string, err error) {
	dir, err := repositoryProjectDir(projectDir)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(opts.Message) == "" {
		return "", fmt.Errorf("commit message is required")
	}
	release, err := gitlease.Repository(ctx, dir)
	if err != nil {
		return "", err
	}
	defer release()
	if err := checkLockedVerify(ctx); err != nil {
		return "", err
	}
	finish, err := gitstate.BeginMutation(ctx, dir, nil)
	if err != nil {
		return "", err
	}
	defer func() {
		if historyErr := finish(ctx); historyErr != nil {
			err = errors.Join(err, fmt.Errorf("record Git history: %w", historyErr))
		}
	}()
	paths := make([]string, 0, len(opts.Paths))
	for _, path := range opts.Paths {
		if path != "" {
			paths = append(paths, path)
		}
	}
	opts.Paths = paths
	if len(paths) > 0 {
		return commitSelected(ctx, dir, opts)
	}
	if !opts.Amend && !opts.StagedOnly {
		if _, code, err := gitexec.Run(ctx, dir, []string{"add", "-A"}, hermeticOpts(0)); err != nil {
			return "", err
		} else if code != 0 {
			return "", fmt.Errorf("git add failed")
		}
	}
	return createCommit(ctx, dir, hermeticOpts(0), opts)
}

func createCommit(ctx context.Context, dir string, run gitexec.Opts, opts GitCommitOpts) (string, error) {
	identity := commitIdentity(ctx, dir)
	if opts.IdentityName != "" {
		identity.Name = opts.IdentityName
	}
	if opts.IdentityEmail != "" {
		identity.Email = opts.IdentityEmail
	}
	run.Profile = gitexec.ProfileHermetic
	run.Identity = &identity
	run.HostSign = opts.Sign
	out, code, err := gitexec.Run(ctx, dir, commitArgs(opts), run)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", NewCommitFailed(out, code)
	}
	hash, err := resolveCommit(ctx, dir, "HEAD")
	notifyRepoChange(ctx, dir, repochange.HeadMoved)
	return hash, err
}

// commitSelected builds the commit in a private index seeded from HEAD, so
// unrelated staged work stays staged and out of the commit. After the commit
// only the selected paths of the live index are updated to the committed entries.
func commitSelected(ctx context.Context, dir string, opts GitCommitOpts) (string, error) {
	if err := checkPartialCommit(dir); err != nil {
		return "", err
	}
	paths := opts.Paths
	scratch, err := gitexec.MakeScratch(ctx, "git-commit-index-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	private := hermeticOpts(0)
	private.IndexFile = filepath.Join(scratch, "index")
	head, err := ResolveOptionalObject(ctx, dir, "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	if head != "" {
		if _, err := restoreGit(ctx, dir, private, "read-tree", head); err != nil {
			return "", err
		}
	}
	if opts.StagedOnly {
		// The live index already holds what this commits.
		if err := selectStaged(ctx, dir, private, paths); err != nil {
			return "", err
		}
		return createCommit(ctx, dir, private, opts)
	}
	live, err := readOperationIndex(ctx, dir, hermeticOpts(0), paths...)
	if err != nil {
		return "", err
	}
	selected, err := selectWorkTree(ctx, dir, private, live, paths)
	if err != nil {
		return "", err
	}
	hash, err := createCommit(ctx, dir, private, opts)
	if err != nil {
		return "", err
	}
	if err := publishIndexDelta(ctx, dir, hermeticOpts(0), live, selected); err != nil {
		return hash, fmt.Errorf("update index after commit %s: %w", hash, err)
	}
	return hash, nil
}

// checkPartialCommit refuses, as Git does, to conclude a merge or a picked
// commit with only some of its files: the history would claim the rest as well.
func checkPartialCommit(dir string) error {
	repo, ok := gitrepo.Discover(dir)
	if !ok {
		return ErrNotRepository
	}
	for name, refusal := range map[string]error{
		"MERGE_HEAD":       operationRefusal("merge_in_progress"),
		"CHERRY_PICK_HEAD": operationRefusal("operation_in_progress", "cherry-pick"),
	} {
		if _, err := os.Lstat(filepath.Join(repo.GitDir, name)); err == nil {
			return refusal
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// selectStaged gives paths in the private index their live index content. The
// tree Git writes from the live index leaves out files only marked for adding,
// and an unresolved conflict has none.
func selectStaged(ctx context.Context, dir string, private gitexec.Opts, paths []string) error {
	tree, code, err := gitexec.Run(ctx, dir, []string{"write-tree"}, hermeticOpts(0))
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("read staged changes: %s", strings.TrimSpace(string(tree)))
	}
	args := append([]string{"--literal-pathspecs", "restore", "--staged", "--source=" + strings.TrimSpace(string(tree)), "--"}, paths...)
	out, code, err := gitexec.Run(ctx, dir, args, private)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("select staged changes: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// selectWorkTree gives paths in the private index their work tree content,
// except a staged deletion, which wins even when the file remains on disk.
func selectWorkTree(ctx context.Context, dir string, private gitexec.Opts, live operationIndex, paths []string) (operationIndex, error) {
	headEntries, err := readOperationIndex(ctx, dir, private, paths...)
	if err != nil {
		return nil, err
	}
	out, code, err := gitexec.Run(ctx, dir, append([]string{"--literal-pathspecs", "add", "--"}, paths...), private)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("git add failed: %s", strings.TrimSpace(string(out)))
	}
	added, err := readOperationIndex(ctx, dir, private, paths...)
	if err != nil {
		return nil, err
	}
	selected := operationIndex{}
	for key, entry := range added {
		if _, deleted := headEntries[operationIndexKey{key.path, 0}]; deleted && !indexHasPath(live, key.path) {
			continue
		}
		selected[key] = entry
	}
	return selected, publishIndexDelta(ctx, dir, private, added, selected)
}

func indexHasPath(index operationIndex, path string) bool {
	for stage := 0; stage <= 3; stage++ {
		if _, ok := index[operationIndexKey{path, stage}]; ok {
			return true
		}
	}
	return false
}

// An amend that names no content changes the message only and keeps HEAD's tree.
func commitArgs(opts GitCommitOpts) []string {
	args := []string{"commit", "-m", opts.Message}
	if opts.Sign {
		args = append(args, "-S")
	}
	if opts.Amend {
		args = append(args, "--amend")
		if !opts.StagedOnly && len(opts.Paths) == 0 {
			args = append(args, "--only")
		}
	}
	return args
}
