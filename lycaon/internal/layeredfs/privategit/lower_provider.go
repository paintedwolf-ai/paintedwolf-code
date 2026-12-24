package privategit

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

type gitAwareLowerProvider struct {
	mgr      *Manager
	viewID   string
	rootID   string
	trunkDir string
}

func (p *gitAwareLowerProvider) resolveBackingRootAndRel(rel string) (string, string, bool, error) {
	rel = cleanSlashRel(rel)
	if !filepath.IsLocal(filepath.FromSlash(rel)) {
		return "", "", false, layeredfs.ErrSymlinkEscape
	}
	if repoRel, subRel, isGit := splitGitRelPath(rel); isGit {
		gitDir, err := readyPrivateGitDir(p.mgr, p.viewID, repoRel)
		if err != nil {
			if errors.Is(err, ErrNoSourceRepository) {
				return "", "", true, fs.ErrNotExist
			}
			return "", "", true, err
		}
		if subRel == "" {
			subRel = "."
		}
		return gitDir, filepath.FromSlash(subRel), true, nil
	}
	if rel == "" {
		rel = "."
	}
	return p.trunkDir, filepath.FromSlash(rel), false, nil
}

func (p *gitAwareLowerProvider) ResolveMutableGitTarget(rel string) (string, bool, bool, error) {
	rel = cleanSlashRel(rel)
	repoRel, subRel, isGit := splitGitRelPath(rel)
	if !isGit {
		return "", false, false, nil
	}
	gitDir, err := readyPrivateGitDir(p.mgr, p.viewID, repoRel)
	if err != nil {
		if errors.Is(err, ErrNoSourceRepository) {
			return "", false, false, nil
		}
		return "", false, true, err
	}
	if subRel == "." || subRel == "" {
		return gitDir, true, true, nil
	}
	return filepath.Join(gitDir, filepath.FromSlash(subRel)), false, true, nil
}

func (p *gitAwareLowerProvider) Lstat(rel string) (layeredfs.LowerEntry, error) {
	rootDir, subRel, _, err := p.resolveBackingRootAndRel(rel)
	if err != nil {
		return layeredfs.LowerEntry{}, err
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return layeredfs.LowerEntry{}, err
	}
	defer func() { _ = root.Close() }()
	if err := confineRootPath(root, subRel, layeredfs.ErrSymlinkEscape); err != nil {
		return layeredfs.LowerEntry{}, err
	}

	info, err := root.Lstat(subRel)
	if err != nil {
		return layeredfs.LowerEntry{}, rootAccessError(root, subRel, false, err, layeredfs.ErrSymlinkEscape)
	}
	entry := fileInfoToLowerEntry(info)
	if entry.Kind == layeredfs.EntrySymlink {
		link, lErr := root.Readlink(subRel)
		if lErr != nil {
			return layeredfs.LowerEntry{}, rootAccessError(root, subRel, false, lErr, layeredfs.ErrSymlinkEscape)
		}
		entry.LinkTarget = link
	}
	return entry, nil
}

func (p *gitAwareLowerProvider) ReadDir(rel string) ([]layeredfs.LowerDirEntry, error) {
	rootDir, subRel, isGit, err := p.resolveBackingRootAndRel(rel)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	if err := confineRootPath(root, subRel, layeredfs.ErrSymlinkEscape); err != nil {
		return nil, err
	}

	info, err := root.Lstat(subRel)
	if err != nil {
		return nil, rootAccessError(root, subRel, false, err, layeredfs.ErrSymlinkEscape)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, layeredfs.ErrSymlinkEscape
	}
	dir, err := root.Open(subRel)
	if err != nil {
		return nil, rootAccessError(root, subRel, true, err, layeredfs.ErrSymlinkEscape)
	}
	defer func() { _ = dir.Close() }()
	openedInfo, err := dir.Stat()
	if err != nil {
		return nil, err
	}
	if !openedInfo.IsDir() || !os.SameFile(info, openedInfo) {
		return nil, layeredfs.ErrSymlinkEscape
	}
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	out := make([]layeredfs.LowerDirEntry, 0, len(entries))
	for _, de := range entries {
		info, iErr := de.Info()
		if iErr != nil {
			continue
		}
		le := fileInfoToLowerEntry(info)
		if !isGit && de.Name() == ".git" {
			le.Kind = layeredfs.EntryDirectory
			le.Mode = fs.ModeDir | 0o755
		}
		out = append(out, layeredfs.LowerDirEntry{
			Name: de.Name(),
			Kind: le.Kind,
			Mode: le.Mode,
			Ino:  le.Ino,
		})
	}
	return out, nil
}

func (p *gitAwareLowerProvider) OpenRead(rel string) (layeredfs.ReadSeekCloser, layeredfs.LowerEntry, error) {
	rootDir, subRel, _, err := p.resolveBackingRootAndRel(rel)
	if err != nil {
		return nil, layeredfs.LowerEntry{}, err
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, layeredfs.LowerEntry{}, err
	}
	defer func() { _ = root.Close() }()
	if err := confineRootPath(root, subRel, layeredfs.ErrSymlinkEscape); err != nil {
		return nil, layeredfs.LowerEntry{}, err
	}

	info, err := root.Lstat(subRel)
	if err != nil {
		return nil, layeredfs.LowerEntry{}, rootAccessError(root, subRel, false, err, layeredfs.ErrSymlinkEscape)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, layeredfs.LowerEntry{}, layeredfs.ErrSymlinkEscape
	}
	if info.IsDir() {
		return nil, layeredfs.LowerEntry{}, syscall.EISDIR
	}
	f, err := root.Open(subRel)
	if err != nil {
		return nil, layeredfs.LowerEntry{}, rootAccessError(root, subRel, true, err, layeredfs.ErrSymlinkEscape)
	}
	openedInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, layeredfs.LowerEntry{}, err
	}
	if openedInfo.IsDir() {
		_ = f.Close()
		return nil, layeredfs.LowerEntry{}, syscall.EISDIR
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
		_ = f.Close()
		return nil, layeredfs.LowerEntry{}, layeredfs.ErrSymlinkEscape
	}
	return f, fileInfoToLowerEntry(openedInfo), nil
}

func (p *gitAwareLowerProvider) Readlink(rel string) (string, error) {
	rootDir, subRel, _, err := p.resolveBackingRootAndRel(rel)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	if err := confineRootPath(root, subRel, layeredfs.ErrSymlinkEscape); err != nil {
		return "", err
	}

	link, err := root.Readlink(subRel)
	if err != nil {
		return "", rootAccessError(root, subRel, false, err, layeredfs.ErrSymlinkEscape)
	}
	return link, nil
}

func (p *gitAwareLowerProvider) ListXattr(_ string) (map[string][]byte, error) {
	return nil, nil
}

func fileInfoToLowerEntry(info fs.FileInfo) layeredfs.LowerEntry {
	kind := layeredfs.EntryRegular
	mode := info.Mode()
	switch {
	case mode.IsDir():
		kind = layeredfs.EntryDirectory
	case mode&fs.ModeSymlink != 0:
		kind = layeredfs.EntrySymlink
	}
	le := layeredfs.LowerEntry{
		Kind:      kind,
		Mode:      mode,
		Size:      info.Size(),
		ModTime:   info.ModTime(),
		CtimeSec:  info.ModTime().Unix(),
		CtimeNsec: int64(info.ModTime().Nanosecond()),
		Nlink:     1,
	}
	fillLowerIdentity(&le, info)
	return le
}

func splitGitRelPath(rel string) (repoRel, subRel string, isGit bool) {
	rel = cleanSlashRel(rel)
	if rel == ".git" {
		return ".", ".", true
	}
	if strings.HasPrefix(rel, ".git/") {
		return ".", strings.TrimPrefix(rel, ".git/"), true
	}
	if strings.HasSuffix(rel, "/.git") {
		return strings.TrimSuffix(rel, "/.git"), ".", true
	}
	if idx := strings.Index(rel, "/.git/"); idx >= 0 {
		return rel[:idx], rel[idx+len("/.git/"):], true
	}
	return "", "", false
}

func cleanSlashRel(rel string) string {
	rel = filepath.ToSlash(filepath.Clean(strings.TrimSpace(rel)))
	rel = strings.TrimPrefix(rel, "./")
	if rel == "" || rel == "/" {
		return "."
	}
	return rel
}
