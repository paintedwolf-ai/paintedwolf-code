package privategit

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

func syncCoreOverlayToWorktree(view *managedView) error {
	if err := syncViewGitOverlay(view); err != nil {
		return err
	}
	if view == nil || view.core == nil || (!view.materialized && view.kernelMounted) {
		return nil
	}
	changes, err := view.core.EnumerateChanges(false)
	if err != nil {
		return err
	}
	for _, ce := range changes {
		if ce.Path.RootID != view.rootID || layeredfs.IsGitMetadataPath(ce.Path.Rel) {
			continue
		}
		dstPath := filepath.Join(view.worktreeDir, filepath.FromSlash(ce.Path.Rel))
		if ce.Deleted || ce.Kind == layeredfs.EntryAbsent {
			_ = os.RemoveAll(dstPath)
			continue
		}
		switch ce.Kind {
		case layeredfs.EntryDirectory:
			if err := os.MkdirAll(dstPath, 0o755); err != nil {
				return err
			}
		case layeredfs.EntrySymlink:
			_ = os.RemoveAll(dstPath)
			if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
				return err
			}
			if err := os.Symlink(ce.Final.LinkTarget, dstPath); err != nil {
				return err
			}
		case layeredfs.EntryRegular:
			raw, rErr := view.core.ReadFile(ce.Path)
			if rErr != nil {
				return rErr
			}
			if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
				return err
			}
			perm := ce.Final.Mode.Perm()
			if perm == 0 {
				perm = 0o644
			}
			// Unlink any existing hardlink to trunkDir before writing private upper-layer bytes.
			_ = os.RemoveAll(dstPath)
			if err := os.WriteFile(dstPath, raw, perm|0o200); err != nil {
				return err
			}
		default:
		}
	}
	return nil
}

type worktreeStatEntry struct {
	kind       layeredfs.EntryKind
	mode       fs.FileMode
	size       int64
	mtimeNano  int64
	ctimeSec   int64
	ctimeNsec  int64
	dev        uint64
	ino        uint64
	linkTarget string
}

func captureWorktreeMutationBaseline(view *managedView, targetWT string) map[string]worktreeStatEntry {
	if view == nil || view.core == nil || (!view.materialized && view.kernelMounted) {
		return nil
	}
	res := make(map[string]worktreeStatEntry)
	_ = filepath.WalkDir(targetWT, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // An entry the walk cannot read is left out of the snapshot.
		}
		rel, rErr := filepath.Rel(targetWT, path)
		if rErr != nil || rel == "." {
			return nil //nolint:nilerr // An entry the walk cannot read is left out of the snapshot.
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		info, iErr := d.Info()
		if iErr != nil || info.IsDir() {
			return nil //nolint:nilerr // An entry the walk cannot read is left out of the snapshot.
		}
		le := fileInfoToLowerEntry(info)
		entry := worktreeStatEntry{
			kind:      le.Kind,
			mode:      le.Mode,
			size:      le.Size,
			mtimeNano: le.ModTime.UnixNano(),
			ctimeSec:  le.CtimeSec,
			ctimeNsec: le.CtimeNsec,
			dev:       le.Dev,
			ino:       le.Ino,
		}
		if entry.kind == layeredfs.EntrySymlink {
			entry.linkTarget, _ = os.Readlink(path)
		}
		res[filepath.ToSlash(rel)] = entry
		return nil
	})
	return res
}

func syncWorktreeMutationsToCore(view *managedView, repoRel string, before map[string]worktreeStatEntry) error {
	if view == nil || view.core == nil || before == nil {
		return nil
	}
	targetWT := view.worktreeDir
	if repoRel != "." {
		targetWT = filepath.Join(view.worktreeDir, filepath.FromSlash(repoRel))
	}
	after := captureWorktreeMutationBaseline(view, targetWT)
	qualify := func(rel string) string {
		if repoRel == "." || repoRel == "" {
			return rel
		}
		return cleanSlashRel(repoRel + "/" + rel)
	}

	for rel, bState := range before {
		if _, exists := after[rel]; !exists {
			qp := layeredfs.QualifiedPath{RootID: view.rootID, Rel: qualify(rel)}
			_ = view.core.Unlink(qp, bState.kind == layeredfs.EntryDirectory)
		}
	}

	for rel, aState := range after {
		bState, existed := before[rel]
		if existed && bState == aState {
			continue
		}
		fullRel := qualify(rel)
		if err := ensureCoreParentDirs(view.core, view.rootID, fullRel); err != nil {
			return err
		}
		qp := layeredfs.QualifiedPath{RootID: view.rootID, Rel: fullRel}
		switch aState.kind {
		case layeredfs.EntrySymlink:
			if existed {
				_ = view.core.Unlink(qp, false)
			}
			if _, err := view.core.Symlink(aState.linkTarget, qp); err != nil {
				return err
			}
		case layeredfs.EntryRegular:
			raw, err := readWorktreeFile(filepath.Join(targetWT, filepath.FromSlash(rel)))
			if err != nil {
				return err
			}
			if _, err := view.core.WriteFile(qp, raw, aState.mode.Perm()); err != nil {
				return err
			}
		default:
		}
	}
	return nil
}

func readWorktreeFile(path string) ([]byte, error) {
	file, err := gitrepo.File(path).Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return io.ReadAll(file)
}

func ensureCoreParentDirs(core *layeredfs.Core, rootID, rel string) error {
	parts := strings.Split(cleanSlashRel(rel), "/")
	for i, cur := 0, ""; i < len(parts)-1; i++ {
		if cur == "" {
			cur = parts[i]
		} else {
			cur = cur + "/" + parts[i]
		}
		qp := layeredfs.QualifiedPath{RootID: rootID, Rel: cur}
		if _, err := core.Stat(qp); os.IsNotExist(err) {
			if _, mErr := core.Mkdir(qp, 0o755); mErr != nil && !os.IsExist(mErr) {
				return mErr
			}
		}
	}
	return nil
}
