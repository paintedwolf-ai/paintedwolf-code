package git

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitlease"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/repochange"
)

// GitCommitOpts selects the message, staged paths, signing, and whether to replace HEAD.
type GitCommitOpts struct {
	Message string
	Paths   []string
	// FromIndex are those of Paths whose content the commit takes from the
	// index, so that Git does not read the files.
	FromIndex  []string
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
	effect, finish, err := gitstate.BeginMutation(ctx, dir, gitstate.MutationPaths{})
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
	if len(paths) == 0 && (opts.Amend || opts.StagedOnly) {
		hash, err = createCommit(effect, dir, commitArgs(opts), hermeticOpts(0), opts)
	} else {
		hash, err = m.commitFiles(effect, dir, opts, paths)
	}
	if hash != "" {
		notifyRepoChange(effect, dir, repochange.HeadMoved)
	}
	return hash, err
}

// commitFiles commits the given paths, or every change when there are none, from
// a private index. A commit that fails keeps what the person had selected. One
// that is made always gets its index, at the next start if need be: otherwise
// its files would stand staged to be reverted.
func (m *gitCommitManager) commitFiles(effect gitstate.Effect, dir string, opts GitCommitOpts, paths []string) (hash string, err error) {
	scratch, remove, err := gitexec.MakeScratch(effect, "git-commit-index-*")
	if err != nil {
		return "", err
	}
	defer remove()
	lock, err := m.lockIndex(dir)
	if err != nil {
		return "", err
	}
	defer func() {
		if settleErr := lock.settle(effect); settleErr != nil {
			err = errors.Join(err, fmt.Errorf("update index after commit %s: %w", hash, settleErr))
		}
	}()
	private := hermeticOpts(0)
	private.IndexFile = filepath.Join(scratch, "index")
	next := private.IndexFile
	if len(paths) == 0 {
		err = stageEverything(effect, dir, lock, private)
	} else {
		next, err = stageSelected(effect, dir, lock, private, paths, opts.FromIndex)
	}
	if err != nil {
		return "", err
	}
	if err := lock.expect(effect, private.IndexFile, next, opts.Amend); err != nil {
		return "", err
	}
	message := filepath.Join(scratch, "message")
	if _, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: scratch, Rel: "message"},
		Source:   strings.NewReader(opts.Message),
		Mode:     0o600,
	}); err != nil {
		return "", err
	}
	args := []string{"commit", "-F", message}
	if opts.Sign {
		args = append(args, "-S")
	}
	if opts.Amend {
		args = append(args, "--amend")
	}
	run := private
	run.Started = lock.begun
	hash, err = createCommit(effect, dir, args, run, opts)
	return hash, lock.step(err)
}

func stageEverything(effect gitstate.Effect, dir string, lock *indexLock, private gitexec.Opts) error {
	if err := copyIndexFile(lock.Index, private.IndexFile); err != nil {
		return err
	}
	out, code, err := gitexec.Change(effect, dir, []string{"add", "-A"}, private)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("git add failed: %s", strings.TrimSpace(string(out)))
	}
	return nil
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

// stageSelected prepares the commit in a private index seeded from HEAD, so
// unrelated staged work stays staged and out of the commit. Selected paths
// take their working-tree content, except those in fromIndex and a staged
// deletion, which wins even when the file remains on disk. It returns the index
// the checkout gets after the commit: its own, with the committed entries for
// the selected paths.
func stageSelected(effect gitstate.Effect, dir string, lock *indexLock, private gitexec.Opts, paths, fromIndex []string) (string, error) {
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
	indexed := func(index operationIndex) operationIndex {
		entries := operationIndex{}
		for key, entry := range index {
			if slices.Contains(fromIndex, key.path) {
				entries[key] = entry
			}
		}
		return entries
	}
	if err := publishIndexDelta(effect, dir, private, indexed(headEntries), indexed(live)); err != nil {
		return "", err
	}
	onDisk := slices.DeleteFunc(slices.Clone(paths), func(path string) bool { return slices.Contains(fromIndex, path) })
	if len(onDisk) > 0 {
		if out, code, err := gitexec.Change(effect, dir, gitAddArgs(onDisk...), private); err != nil {
			return "", err
		} else if code != 0 {
			return "", fmt.Errorf("git add failed: %s", strings.TrimSpace(string(out)))
		}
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
	next := private
	next.IndexFile += ".next"
	if err := copyIndexFile(lock.Index, next.IndexFile); err != nil {
		return "", err
	}
	if err := publishIndexDelta(effect, dir, next, live, selected); err != nil {
		return "", err
	}
	refreshIndex(effect, dir, next)
	return next.IndexFile, nil
}

// StagedAsOnDisk returns those of paths whose content on disk the index holds
// already, so that a commit need not read the files.
func StagedAsOnDisk(ctx context.Context, projectDir string, paths []string) ([]string, error) {
	dir, err := repositoryProjectDir(projectDir)
	if err != nil || len(paths) == 0 {
		return nil, err
	}
	index, err := readOperationIndex(ctx, dir, hermeticOpts(0), paths...)
	if err != nil {
		return nil, err
	}
	var staged []string
	for _, path := range paths {
		entry, ok := index[operationIndexKey{path, 0}]
		if !ok || entry.mode.IsDir() {
			continue
		}
		onDisk, err := readOperationContent(dir, path)
		if err != nil {
			return nil, err
		}
		stored, err := readRestoreObject(ctx, dir, hermeticOpts(0), restoreTreeEntry{exists: true, object: entry.oid, mode: entry.mode}, "--filters", "--path="+path)
		if err != nil {
			return nil, err
		}
		if sameContent(onDisk, stored) {
			staged = append(staged, path)
		}
	}
	return staged, nil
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
