package privategit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
)

// RepositoryState excludes volatile stat data. Stash history matters even
// when several stacks have the same tip.
// Commits reachable only through other reflogs do not keep the worker folder.
type RepositoryState struct {
	Head, Detached, Index, Stash string
	Refs                         map[string]string
	Stashes                      []StashEntry
	StagedIndex                  []IndexEntry
	StagedIndexSet               bool
}

func (s RepositoryState) Digest() string {
	h := sha256.New()
	fmt.Fprintf(h, "%q %q %q %q\n", s.Head, s.Detached, s.Index, s.Stash)
	for _, ref := range slices.Sorted(maps.Keys(s.Refs)) {
		fmt.Fprintf(h, "%q %q\n", ref, s.Refs[ref])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// SavedState is the repository that a checkpoint restores from HEAD's branch and the refs it holds. The
// ref "HEAD" is the commit of a HEAD on no branch.
func SavedState(head string, refs map[string]string) RepositoryState {
	state := RepositoryState{Head: head, Refs: refs}
	if oid, detached := refs["HEAD"]; detached {
		state.Refs = maps.Clone(refs)
		delete(state.Refs, "HEAD")
		if head == "" {
			state.Detached = oid
		}
	}
	return state
}

// SavedStateWithExtras is the repository that a checkpoint restores, including stashes and staged index.
func SavedStateWithExtras(head string, refs map[string]string, stashes []StashEntry, staged []IndexEntry, stagedSet bool) RepositoryState {
	state := SavedState(head, refs)
	state.Stashes = stashes
	state.StagedIndex = staged
	state.StagedIndexSet = stagedSet
	return state
}

var ErrUnstableRepository = errors.New("repository metadata is incomplete, locked or changing")

// ReadRepositoryState runs Git only on a private scratch copy. In particular
// neither the repository's config nor its alternates select code or objects.
func ReadRepositoryState(ctx context.Context, dir, common string, requireObjects bool) (RepositoryState, error) {
	tmp, err := os.MkdirTemp("", "repository-state-")
	if err != nil {
		return RepositoryState{}, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	layout := sourceRepoLayout{gitDir: dir, commonDir: common, worktreeDir: filepath.Dir(dir)}
	ok, err := tryCaptureSourceMetadataOnce(ctx, layout, tmp, CopiedWorktree, requireComplete, 0, nil)
	if err != nil {
		return RepositoryState{}, err
	}
	if !ok {
		return RepositoryState{}, fmt.Errorf("%w: %s", ErrUnstableRepository, dir)
	}
	if err := os.Remove(filepath.Join(tmp, "config")); err != nil {
		return RepositoryState{}, err
	}
	repo, err := openPrivateRepo(filepath.Dir(tmp), tmp)
	if err != nil {
		return RepositoryState{}, err
	}
	defer repo.close()
	head, err := repo.head()
	if err != nil {
		return RepositoryState{}, err
	}
	tips, refs, err := repo.tips(ctx, filepath.Join(tmp, "objects"))
	if err != nil {
		return RepositoryState{}, err
	}
	// The capture reader resolves only direct refs. Do not silently lose
	// a symbolic alias or accept a partial packed listing on disposal.
	if err := checkCapturedRefs(repo.root, refs); err != nil {
		return RepositoryState{}, err
	}
	state := RepositoryState{Head: head.symbolic, Refs: refs}
	if head.symbolic == "" {
		state.Detached = head.oid
	}
	raw, err := readBoundedRegularFromDir(filepath.Join(tmp, "logs", "refs"), "stash", maxGitMetadataBytes)
	if err == nil {
		state.Stash = sha256HexBytes(raw)
	} else if !errors.Is(err, os.ErrNotExist) {
		return RepositoryState{}, err
	}
	if state.Stashes, err = repo.stashEntries(refs); err != nil {
		return RepositoryState{}, err
	}
	if requireObjects {
		if state.Stash != "" {
			return RepositoryState{}, fmt.Errorf("stash history requires a retained folder")
		}
		if err := checkProjectObjects(ctx, tmp, common, tips); err != nil {
			return RepositoryState{}, err
		}
	}
	state.Index, err = indexState(ctx, tmp)
	return state, err
}

func checkCapturedRefs(root *os.Root, refs map[string]string) error {
	raw, _, err := readBoundedRegularFromRoot(root, "packed-refs", maxGitMetadataBytes)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if peeled, ok := strings.CutPrefix(line, "^"); ok && len(peeled) == 40 && isHexString(peeled) {
			continue
		}
		oid, name, ok := strings.Cut(line, " ")
		if !ok || len(oid) != 40 || !isHexString(oid) || !isValidGitRefName(name) || refs[name] == "" {
			return ErrCorruptObjectStore
		}
	}
	return walkRootTree(root, "refs", func(folder *os.Root, rel string, d os.DirEntry) error {
		if d.IsDir() {
			return nil
		}
		raw, _, err := readBoundedRegularFromRoot(folder, d.Name(), gitrepo.MaxRefBytes)
		if err != nil {
			return err
		}
		ref := filepath.ToSlash(rel)
		if target, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "ref:"); ok {
			target = strings.TrimSpace(target)
			if !isValidGitRefName(target) {
				return ErrCorruptObjectStore
			}
			refs[ref] = "ref: " + target
		}
		return nil
	})
}

func writeInspectionFile(dir, name, body string) error {
	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(filepath.Join(dir, name)),
		Source:   strings.NewReader(body),
		Mode:     0o600,
		DirMode:  0o700,
	})
	return err
}

// Matching names are insufficient if only the worker still has an object.
func checkProjectObjects(ctx context.Context, tmp, common string, tips []string) error {
	objects := filepath.Join(common, "objects")
	if !filepath.IsAbs(objects) || strings.ContainsAny(objects, "\r\n") {
		return ErrUnauthorizedGitTarget
	}
	if _, err := os.Lstat(filepath.Join(objects, "info", "alternates")); !errors.Is(err, os.ErrNotExist) {
		return errors.Join(ErrUnauthorizedGitTarget, err)
	}
	if err := os.MkdirAll(filepath.Join(tmp, "objects", "info"), 0o700); err != nil {
		return err
	}
	if err := writeInspectionFile(tmp, "objects/info/alternates", objects+"\n"); err != nil {
		return err
	}
	_, err := verifyStoreConnectivity(ctx, filepath.Join(tmp, "objects"), tips)
	return err
}

func indexState(ctx context.Context, dir string) (string, error) {
	hash := sha256.New()
	_, code, err := gitexec.RunTo(ctx, dir, []string{"--git-dir=" + dir, "ls-files", "--stage", "-z"},
		gitexec.Opts{Profile: gitexec.ProfileHermetic, Offline: true}, hash)
	if code != 0 || err != nil {
		return "", errors.Join(err, fmt.Errorf("inspect staged paths (exit %d)", code))
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// RebuildsFrom requires the exact state the checkpoint restorer creates:
// HEAD, branch/tag refs, stashes, and staged index (or HEAD's tree for legacy checkpoints).
// given are the refs that the project gave the repository, which saved leaves out while they are unchanged.
func (s RepositoryState) RebuildsFrom(ctx context.Context, saved RepositoryState, given map[string]string, stores []string) (bool, error) {
	if saved.Head != s.Head || saved.Detached != s.Detached {
		return false, nil
	}
	if !sameStashes(s.Stashes, saved.Stashes) || (s.Stash != "" && len(s.Stashes) == 0) {
		return false, nil
	}
	currentRefs := s.Refs
	if len(saved.Stashes) > 0 && currentRefs["refs/stash"] == saved.Stashes[0].OID {
		currentRefs = maps.Clone(currentRefs)
		delete(currentRefs, "refs/stash")
	}
	if !sameBeyond(currentRefs, saved.Refs, given) {
		return false, nil
	}
	refs, oid := saved.Refs, saved.Detached
	if saved.Head != "" {
		oid = refs[saved.Head]
	}
	if len(oid) != 40 || !isHexString(oid) {
		return false, nil
	}
	tmp, err := os.MkdirTemp("", "checkpoint-index-")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	var paths []string
	for _, dir := range stores {
		if !filepath.IsAbs(dir) || strings.ContainsAny(dir, "\r\n") {
			return false, ErrUnauthorizedGitTarget
		}
		if info, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return false, err
		} else if !info.IsDir() {
			return false, ErrCorruptObjectStore
		}
		paths = append(paths, dir)
	}
	if err := gitrepo.CreateBorrowing(tmp, paths...); err != nil {
		return false, err
	}
	// Verify every saved history, stash, and staged object against the retained stores.
	tips := make([]string, 0, len(refs)+len(saved.Stashes)+len(saved.StagedIndex)+1)
	for _, tip := range append(slices.Collect(maps.Values(refs)), oid) {
		if len(tip) != 40 || !isHexString(tip) {
			return false, ErrCorruptObjectStore
		}
		tips = append(tips, tip)
	}
	for _, st := range saved.Stashes {
		if len(st.OID) != 40 || !isHexString(st.OID) {
			return false, ErrCorruptObjectStore
		}
		tips = append(tips, st.OID)
	}
	for _, entry := range saved.StagedIndex {
		if entry.Mode == "160000" {
			continue
		}
		if len(entry.OID) != 40 || !isHexString(entry.OID) {
			return false, ErrCorruptObjectStore
		}
		tips = append(tips, entry.OID)
	}
	if _, err := verifyStoreConnectivity(ctx, filepath.Join(tmp, "objects"), tips); err != nil {
		return false, err
	}
	if saved.StagedIndexSet {
		return indexStateFromEntries(saved.StagedIndex) == s.Index, nil
	}
	_, code, err := gitexec.Run(ctx, tmp, []string{"--git-dir=" + tmp, "read-tree", oid}, gitexec.Opts{Profile: gitexec.ProfileHermetic, Offline: true})
	if err != nil || code != 0 {
		return false, errors.Join(err, fmt.Errorf("read checkpoint tree (exit %d)", code))
	}
	index, err := indexState(ctx, tmp)
	return err == nil && index == s.Index, err
}

func sameStashes(a, b []StashEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].OID != b[i].OID || a[i].Message != b[i].Message {
			return false
		}
	}
	return true
}

func indexStateFromEntries(entries []IndexEntry) string {
	hash := sha256.New()
	for _, e := range entries {
		fmt.Fprintf(hash, "%s %s %d\t%s\x00", e.Mode, e.OID, e.Stage, e.Path)
	}
	return hex.EncodeToString(hash.Sum(nil))
}
