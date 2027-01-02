package privategit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/gitexec"
)

// GitExecutor executes host repository operations against a view's private Git state offline.
// It never reaches a remote: Git refuses every transport it runs, and it tells Git directly
// where the repository, worktree, and object stores live rather than trusting worker-writable
// control files such as objects/info/alternates, commondir, info/grafts, or refs/replace.
// It is read/ref/index only and never copies newly created objects back into the worker's store.
type GitExecutor struct {
	mgr    *Manager
	viewID string
}

// NewGitExecutor constructs a GitExecutor for viewID.
func NewGitExecutor(mgr *Manager, viewID string) *GitExecutor {
	return &GitExecutor{mgr: mgr, viewID: viewID}
}

// Run executes a Git command in repoRel ("." for primary repo or submodule path) within the view.
func (e *GitExecutor) Run(ctx context.Context, repoRel string, args ...string) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("privategit: git subcommand is required")
	}
	staged, err := openStagedViewRepo(ctx, e.mgr, e.viewID, repoRel)
	if err != nil {
		return "", err
	}
	defer staged.close()

	out, runErr := staged.run(ctx, args, nil)
	return out, errors.Join(runErr, staged.opened.unchanged())
}

// RestoreGitState describes the refs, stashes, and staged index to restore into a view's repository.
type RestoreGitState struct {
	HeadRef        string
	HeadOID        string
	Refs           map[string]string
	Stashes        []StashEntry
	StagedIndex    []IndexEntry
	StagedIndexSet bool
}

// RestoreRefs stages the private object store once and atomically updates refs via
// git update-ref --stdin, then sets HEAD and refreshes the index for headOID.
func (e *GitExecutor) RestoreRefs(
	ctx context.Context,
	repoRel string,
	headRef string,
	headOID string,
	refs map[string]string,
) error {
	return e.RestoreState(ctx, repoRel, RestoreGitState{
		HeadRef: headRef,
		HeadOID: headOID,
		Refs:    refs,
	})
}

// RestoreState stages the private object store once and restores refs, HEAD, stashes, and staged index.
func (e *GitExecutor) RestoreState(ctx context.Context, repoRel string, state RestoreGitState) error {
	staged, err := openStagedViewRepo(ctx, e.mgr, e.viewID, repoRel)
	if err != nil {
		return err
	}
	defer staged.close()

	updates := make(map[string]string, len(state.Refs)+1)
	for ref, oid := range state.Refs {
		if ref == "" || oid == "" {
			continue
		}
		updates[ref] = oid
	}
	if state.HeadRef != "" && state.HeadOID != "" {
		updates[state.HeadRef] = state.HeadOID
	} else if state.HeadRef == "" && state.HeadOID != "" {
		updates["HEAD"] = state.HeadOID
	}

	var runErr error
	if len(updates) > 0 {
		refNames := make([]string, 0, len(updates))
		for ref := range updates {
			refNames = append(refNames, ref)
		}
		sort.Strings(refNames)
		var batch bytes.Buffer
		for _, ref := range refNames {
			batch.WriteString("update ")
			batch.WriteString(ref)
			batch.WriteByte(0)
			batch.WriteString(updates[ref])
			batch.WriteByte(0)
			batch.WriteByte(0)
		}
		if _, err := staged.run(ctx, []string{"update-ref", "--stdin", "-z", "--no-deref"}, batch.Bytes()); err != nil {
			runErr = err
		}
	}
	if runErr == nil && state.HeadRef != "" {
		if _, err := staged.run(ctx, []string{"symbolic-ref", "HEAD", state.HeadRef}, nil); err != nil {
			runErr = err
		}
	}
	if runErr == nil && len(state.Stashes) > 0 {
		if _, err := staged.run(ctx, []string{"stash", "clear"}, nil); err != nil {
			runErr = err
		}
		for i := len(state.Stashes) - 1; runErr == nil && i >= 0; i-- {
			st := state.Stashes[i]
			if st.OID == "" {
				continue
			}
			msg := st.Message
			if msg == "" {
				msg = "stash"
			}
			if _, err := staged.run(ctx, []string{"stash", "store", "-m", msg, st.OID}, nil); err != nil {
				runErr = err
			}
		}
	}
	if runErr == nil && state.StagedIndexSet {
		if _, err := staged.run(ctx, []string{"read-tree", "--empty"}, nil); err != nil {
			runErr = err
		} else if len(state.StagedIndex) > 0 {
			var info bytes.Buffer
			for _, entry := range state.StagedIndex {
				fmt.Fprintf(&info, "%s %s %d\t%s\x00", entry.Mode, entry.OID, entry.Stage, entry.Path)
			}
			if _, err := staged.run(ctx, []string{"update-index", "-z", "--index-info"}, info.Bytes()); err != nil {
				runErr = err
			}
		}
	} else if runErr == nil && state.HeadOID != "" {
		if _, err := staged.run(ctx, []string{"read-tree", state.HeadOID}, nil); err != nil {
			runErr = err
		}
	}
	return errors.Join(runErr, staged.opened.unchanged())
}

type stagedViewRepo struct {
	targetWT       string
	privGitDir     string
	opened         *openedRepo
	hostObjDir     string
	hostAlternates []string
}

func openStagedViewRepo(
	ctx context.Context,
	mgr *Manager,
	viewID string,
	repoRel string,
) (*stagedViewRepo, error) {
	view, err := getManagedView(mgr, viewID)
	if err != nil {
		return nil, err
	}
	if !view.materialized {
		if err := verifyActiveMountedView(mgr, view, "", ""); err != nil {
			return nil, err
		}
	}
	repoRel = cleanSlashRel(repoRel)
	if err := openForHost(ctx, mgr, view, repoRel); err != nil {
		return nil, err
	}

	targetWT := view.worktreeDir
	if repoRel != "." {
		targetWT = filepath.Join(view.worktreeDir, filepath.FromSlash(repoRel))
	}

	privGitDir, err := readyPrivateGitDir(ctx, mgr, viewID, repoRel)
	if err != nil {
		return nil, err
	}

	if err := syncViewGitOverlay(view); err != nil {
		return nil, err
	}

	opened, err := openViewRepo(mgr, view, privGitDir)
	if err != nil {
		return nil, err
	}
	if _, _, err := readBoundedRegularFromRoot(opened.root, "config", maxGitMetadataBytes); err != nil && !errors.Is(err, fs.ErrNotExist) {
		opened.close()
		return nil, err
	}

	hostObjDir, err := os.MkdirTemp(mgr.store.RootDir(), "exec-objects-*")
	if err != nil {
		opened.close()
		return nil, fmt.Errorf("privategit: create host object staging dir: %w", err)
	}

	if err := stagePrivateObjects(opened.root, hostObjDir); err != nil {
		opened.close()
		_ = os.RemoveAll(hostObjDir)
		return nil, err
	}
	hostAlternates := append([]string{mgr.store.ObjectsDir()}, presentObjectDirs(view.projectObjects(repoRel))...)
	return &stagedViewRepo{
		targetWT:       targetWT,
		privGitDir:     privGitDir,
		opened:         opened,
		hostObjDir:     hostObjDir,
		hostAlternates: hostAlternates,
	}, nil
}

func (s *stagedViewRepo) run(ctx context.Context, args []string, input []byte) (string, error) {
	out, code, runErr := gitexec.Run(ctx, s.targetWT, args, gitexec.Opts{
		Profile:             gitexec.ProfileHermetic,
		Offline:             true,
		GitDir:              s.privGitDir,
		CommonDir:           s.privGitDir,
		WorkTree:            s.targetWT,
		ObjectDir:           s.hostObjDir,
		AlternateObjectDirs: s.hostAlternates,
		DisableGrafts:       true,
		NoReplaceObjects:    true,
		Input:               input,
		Identity: &gitexec.Identity{
			Name:      "Painted Wolf Worker",
			Email:     "worker@paintedwolf.dev",
			Timestamp: time.Now(),
		},
		ExtraConfig: []string{
			"repack.writeBitmaps=false",
			"gc.auto=0",
		},
	})
	if runErr != nil || code != 0 {
		return string(out), fmt.Errorf("git %v failed (exit %d): %w: %s", args, code, runErr, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func (s *stagedViewRepo) close() {
	s.opened.close()
	_ = os.RemoveAll(s.hostObjDir)
}

// stagePrivateObjects copies loose object fanouts and packs from the worker's repository into a
// host-owned directory, skipping objects/info (including alternates) and refusing symlinks.
func stagePrivateObjects(repoRoot *os.Root, hostObjDir string) error {
	objects, err := openFolderIn(repoRoot, "objects")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = objects.Close() }()

	entries, err := fs.ReadDir(objects.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "info" {
			continue
		}
		if name != "pack" && (len(name) != 2 || !isHexString(name)) {
			continue
		}
		sub, err := openFolderIn(objects, name)
		if err != nil {
			return err
		}
		err = stageObjectSubdir(sub, filepath.Join(hostObjDir, name))
		_ = sub.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func stageObjectSubdir(src *os.Root, dstDir string) error {
	entries, err := fs.ReadDir(src.FS(), ".")
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Type()&fs.ModeSymlink != 0 {
			return errNotFollowed
		}
		if entry.IsDir() {
			continue
		}
		f, _, err := openRegularFromRoot(src, entry.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		dstPath := filepath.Join(dstDir, entry.Name())
		_, replaceErr := fseffect.Replace(fseffect.ReplaceRequest{
			Location: fseffect.PathLocation(dstPath),
			Source:   f,
			Mode:     0o600,
			DirMode:  0o700,
		})
		if err := errors.Join(replaceErr, f.Close()); err != nil {
			return err
		}
	}
	return nil
}
