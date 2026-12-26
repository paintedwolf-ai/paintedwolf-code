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

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
)

// RepositoryState excludes volatile stat data. Stash history matters even
// when several stacks have the same tip.
type RepositoryState struct {
	Head, Detached, Index, Stash string
	Refs                         map[string]string
}

func (s RepositoryState) Digest() string {
	h := sha256.New()
	fmt.Fprintf(h, "%q %q %q %q\n", s.Head, s.Detached, s.Index, s.Stash)
	for _, ref := range slices.Sorted(maps.Keys(s.Refs)) {
		fmt.Fprintf(h, "%q %q\n", ref, s.Refs[ref])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ReadRepositoryState runs Git only on a private scratch copy. In particular
// neither the repository's config nor its alternates select code or objects.
func ReadRepositoryState(ctx context.Context, dir, common string) (RepositoryState, error) {
	tmp, err := os.MkdirTemp("", "repository-state-")
	if err != nil {
		return RepositoryState{}, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	layout := sourceRepoLayout{gitDir: dir, commonDir: common, worktreeDir: filepath.Dir(dir)}
	ok, err := tryCaptureSourceMetadataOnce(layout, tmp, 0, nil)
	if err != nil {
		return RepositoryState{}, err
	}
	if !ok {
		return RepositoryState{}, fmt.Errorf("git metadata changed during inspection of %s", dir)
	}
	if err := os.Remove(filepath.Join(tmp, "config")); err != nil {
		return RepositoryState{}, err
	}
	head, oid, detached, err := resolveHeadState(tmp)
	if err != nil {
		return RepositoryState{}, err
	}
	_, refs, err := collectCapturedRefAndIndexOIDs(ctx, tmp)
	if err != nil {
		return RepositoryState{}, err
	}
	state := RepositoryState{Head: head, Refs: refs}
	if detached {
		state.Detached = oid
	}
	raw, err := readBoundedRegularFromDir(filepath.Join(tmp, "logs", "refs"), "stash", maxGitMetadataBytes)
	if err == nil {
		state.Stash = sha256HexBytes(raw)
	} else if !errors.Is(err, os.ErrNotExist) {
		return RepositoryState{}, err
	}
	state.Index, err = indexState(ctx, tmp)
	return state, err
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

// RebuildsFrom requires the exact state the current checkpoint restorer
// creates: symbolic HEAD, branch refs and the index read from HEAD's tree.
func (s RepositoryState) RebuildsFrom(ctx context.Context, head string, refs map[string]string, stores []string) (bool, error) {
	if head == "" || head != s.Head || s.Detached != "" || s.Stash != "" || !maps.Equal(s.Refs, refs) {
		return false, nil
	}
	oid := refs[head]
	if len(oid) != 40 || !isHexString(oid) {
		return false, nil
	}
	tmp, err := os.MkdirTemp("", "checkpoint-index-")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	for _, sub := range gitrepo.BorrowingMetadataDirs() {
		if err := os.MkdirAll(filepath.Join(tmp, sub), 0o700); err != nil {
			return false, err
		}
	}
	var paths strings.Builder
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
		paths.WriteString(dir + "\n")
	}
	if err := os.WriteFile(filepath.Join(tmp, "objects/info/alternates"), []byte(paths.String()), 0o600); err != nil {
		return false, err
	}
	if err := os.WriteFile(filepath.Join(tmp, "HEAD"), []byte(oid+"\n"), 0o600); err != nil {
		return false, err
	}
	_, code, err := gitexec.Run(ctx, tmp, []string{"--git-dir=" + tmp, "read-tree", oid}, gitexec.Opts{Profile: gitexec.ProfileHermetic, Offline: true})
	if err != nil || code != 0 {
		return false, errors.Join(err, fmt.Errorf("read checkpoint tree (exit %d)", code))
	}
	index, err := indexState(ctx, tmp)
	return err == nil && index == s.Index, err
}
