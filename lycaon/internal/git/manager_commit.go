package git

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitlease"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/repochange"
)

// GitCommitOpts selects the message, staged paths, signing, and whether to replace HEAD.
type GitCommitOpts struct {
	Message    string
	Paths      []string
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
	effect, finish, err := gitstate.BeginMutation(ctx, dir, nil)
	if err != nil {
		return "", err
	}
	defer finish()
	paths := make([]string, 0, len(opts.Paths))
	for _, path := range opts.Paths {
		if path != "" {
			paths = append(paths, path)
		}
	}
	switch {
	case len(paths) > 0:
		hash, err = commitSelected(effect, dir, opts, paths)
	case opts.Amend || opts.StagedOnly:
		hash, err = createCommit(effect, dir, commitArgs(opts), hermeticOpts(0), opts)
	default:
		hash, err = commitAll(effect, dir, m.lockRecords, func(run gitexec.Opts) (string, error) {
			return createCommit(effect, dir, commitArgs(opts), run, opts)
		})
	}
	if hash != "" {
		notifyRepoChange(effect, dir, repochange.HeadMoved)
	}
	return hash, err
}

// commitAll commits every change in the checkout. It stages in a private index,
// so a commit that fails keeps what the person had selected. The given commit
// runs on that index.
func commitAll(effect gitstate.Effect, dir, lockRecords string, commit func(gitexec.Opts) (string, error)) (string, error) {
	scratch, err := gitexec.MakeScratch(effect, "git-commit-index-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	lock, err := lockIndex(lockRecords, dir)
	if err != nil {
		return "", err
	}
	defer lock.release()
	private := hermeticOpts(0)
	private.IndexFile = filepath.Join(scratch, "index")
	if err := lock.copyTo(private.IndexFile); err != nil {
		return "", err
	}
	out, code, err := gitexec.Change(effect, dir, []string{"add", "-A"}, private)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("git add failed: %s", strings.TrimSpace(string(out)))
	}
	hash, err := commit(private)
	if err != nil {
		return hash, err
	}
	if err := lock.replaceWith(private.IndexFile); err != nil {
		return hash, fmt.Errorf("update index after commit %s: %w", hash, err)
	}
	return hash, nil
}

func createCommit(effect gitstate.Effect, dir string, args []string, run gitexec.Opts, opts GitCommitOpts) (string, error) {
	identity := commitIdentity(effect, dir)
	if opts.IdentityName != "" {
		identity.Name = opts.IdentityName
	}
	if opts.IdentityEmail != "" {
		identity.Email = opts.IdentityEmail
	}
	run.Profile = gitexec.ProfileHermetic
	run.Identity = &identity
	run.HostSign = opts.Sign
	out, code, err := gitexec.Change(effect, dir, args, run)

	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", NewCommitFailed(out, code)
	}
	return ReadHeadSHA(dir)
}

// commitSelected builds the commit in a private index seeded from HEAD, so
// unrelated staged work stays staged and out of the commit. Selected paths
// take their working-tree content, except a staged deletion, which wins even
// when the file remains on disk. After the commit only the selected paths of
// the live index are updated to the committed entries.
func commitSelected(effect gitstate.Effect, dir string, opts GitCommitOpts, paths []string) (string, error) {
	scratch, err := gitexec.MakeScratch(effect, "git-commit-index-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	private := hermeticOpts(0)
	private.IndexFile = filepath.Join(scratch, "index")
	head, err := ResolveOptionalObject(effect, dir, "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	if head != "" {
		if _, err := changeGit(effect, dir, private, "read-tree", head); err != nil {
			return "", err
		}
	}
	live, err := readOperationIndex(effect, dir, hermeticOpts(0), paths...)
	if err != nil {
		return "", err
	}
	headEntries, err := readOperationIndex(effect, dir, private, paths...)
	if err != nil {
		return "", err
	}
	if out, code, err := gitexec.Change(effect, dir, append([]string{"--literal-pathspecs", "add", "--"}, paths...), private); err != nil {
		return "", err
	} else if code != 0 {
		return "", fmt.Errorf("git add failed: %s", strings.TrimSpace(string(out)))
	}
	added, err := readOperationIndex(effect, dir, private, paths...)
	if err != nil {
		return "", err
	}
	selected := operationIndex{}
	for key, entry := range added {
		if _, deleted := headEntries[operationIndexKey{key.path, 0}]; deleted && !indexHasPath(live, key.path) {
			continue
		}
		selected[key] = entry
	}
	if err := publishIndexDelta(effect, dir, private, added, selected); err != nil {
		return "", err
	}
	args := []string{"commit", "-m", opts.Message}
	if opts.Sign {
		args = append(args, "-S")
	}
	if opts.Amend {
		args = append(args, "--amend")
	}
	hash, err := createCommit(effect, dir, args, private, opts)
	if err != nil {
		return "", err
	}
	if err := publishIndexDelta(effect, dir, hermeticOpts(0), live, selected); err != nil {
		return hash, fmt.Errorf("update index after commit %s: %w", hash, err)
	}
	return hash, nil
}

func indexHasPath(index operationIndex, path string) bool {
	for stage := 0; stage <= 3; stage++ {
		if _, ok := index[operationIndexKey{path, stage}]; ok {
			return true
		}
	}
	return false
}

// A message-only amend keeps HEAD's tree rather than the live index.
func commitArgs(opts GitCommitOpts) []string {
	args := []string{"commit", "-m", opts.Message}
	if opts.Sign {
		args = append(args, "-S")
	}
	if opts.Amend {
		args = append(args, "--amend", "--only")
	}
	return args
}
