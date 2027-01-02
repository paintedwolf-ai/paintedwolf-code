package privategit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/projectroot"
)

type gitAwareLowerProvider struct {
	mgr      *Manager
	viewID   string
	rootID   string
	trunkDir string
}

// lowerPath is a path of the view in the folder that has it.
type lowerPath struct {
	root *os.Root
	rel  string
	// git is a path in a private .git, and dotGit that folder itself.
	git, dotGit bool
}

func (p *gitAwareLowerProvider) openLower(rel string) (lowerPath, error) {
	rel = cleanSlashRel(rel)
	if !filepath.IsLocal(filepath.FromSlash(rel)) {
		return lowerPath{}, layeredfs.ErrSymlinkEscape
	}
	at := lowerPath{rel: filepath.FromSlash(rel)}
	dir := p.trunkDir
	if repoRel, subRel, isGit := splitGitRelPath(rel); isGit {
		gitDir, err := readyPrivateGitDir(context.Background(), p.mgr, p.viewID, repoRel)
		if errors.Is(err, ErrNoSourceRepository) {
			err = fs.ErrNotExist
		}
		if err != nil {
			return lowerPath{}, err
		}
		at = lowerPath{rel: filepath.FromSlash(subRel), git: true, dotGit: subRel == "."}
		dir = gitDir
		if inProjectObjects(subRel) && subRel != projectObjectsName {
			view, err := getManagedView(p.mgr, p.viewID)
			if err == nil {
				at.root, at.rel, err = openBehind(view.projectObjects(cleanSlashRel(repoRel)), subRel)
			}
			at.rel = filepath.FromSlash(at.rel)
			return at, err
		}
	}
	var err error
	at.root, err = os.OpenRoot(dir)
	return at, err
}

func (p *gitAwareLowerProvider) ResolveMutableGitTarget(rel string) (string, bool, bool, error) {
	rel = cleanSlashRel(rel)
	repoRel, subRel, isGit := splitGitRelPath(rel)
	if !isGit || inProjectObjects(subRel) {
		return "", false, false, nil
	}
	gitDir, err := readyPrivateGitDir(context.Background(), p.mgr, p.viewID, repoRel)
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

func gitFolderEntry(entry layeredfs.LowerEntry) layeredfs.LowerEntry {
	entry.Kind, entry.Mode, entry.Ino = layeredfs.EntryDirectory, fs.ModeDir|0o755, layeredfs.GitFolderIno
	return entry
}

func (p *gitAwareLowerProvider) Lstat(rel string) (layeredfs.LowerEntry, error) {
	if entry, unprepared := p.mgr.UnpreparedRepository(p.viewID, layeredfs.QualifiedPath{RootID: p.rootID, Rel: cleanSlashRel(rel)}); unprepared {
		return entry, nil
	}
	at, err := p.openLower(rel)
	if err != nil {
		return layeredfs.LowerEntry{}, err
	}
	root, subRel := at.root, at.rel
	defer func() { _ = root.Close() }()
	if err := confineRootPath(root, subRel, layeredfs.ErrSymlinkEscape); err != nil {
		return layeredfs.LowerEntry{}, err
	}

	info, err := root.Lstat(subRel)
	if err != nil {
		return layeredfs.LowerEntry{}, rootAccessError(root, subRel, false, err, layeredfs.ErrSymlinkEscape)
	}
	entry := fileInfoToLowerEntry(info)
	if at.dotGit {
		entry = gitFolderEntry(entry)
	}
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
	at, err := p.openLower(rel)
	if err != nil {
		return nil, err
	}
	root, subRel := at.root, at.rel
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
	if !info.IsDir() {
		return nil, syscall.ENOTDIR
	}
	dir, err := root.OpenRoot(subRel)
	if err != nil {
		return nil, rootAccessError(root, subRel, true, err, layeredfs.ErrSymlinkEscape)
	}
	defer func() { _ = dir.Close() }()
	openedInfo, err := dir.Stat(".")
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, openedInfo) {
		return nil, layeredfs.ErrSymlinkEscape
	}
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return nil, err
	}
	out := make([]layeredfs.LowerDirEntry, 0, len(entries))
	for _, de := range entries {
		if at.dotGit && de.Name() == projectObjectsName {
			continue
		}
		info, iErr := de.Info()
		if iErr != nil {
			continue
		}
		le := fileInfoToLowerEntry(info)
		if !at.git && de.Name() == ".git" {
			le = gitFolderEntry(le)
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
	at, err := p.openLower(rel)
	if err != nil {
		return nil, layeredfs.LowerEntry{}, err
	}
	root, subRel := at.root, at.rel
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
	f, err := gitrepo.OpenFileIn(root, subRel)
	if errors.Is(err, gitrepo.ErrNotAFile) {
		return nil, layeredfs.LowerEntry{}, layeredfs.ErrSymlinkEscape
	}
	if err != nil {
		return nil, layeredfs.LowerEntry{}, rootAccessError(root, subRel, true, err, layeredfs.ErrSymlinkEscape)
	}
	openedInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, layeredfs.LowerEntry{}, err
	}
	if !os.SameFile(info, openedInfo) {
		_ = f.Close()
		return nil, layeredfs.LowerEntry{}, layeredfs.ErrSymlinkEscape
	}
	return f, fileInfoToLowerEntry(openedInfo), nil
}

func (p *gitAwareLowerProvider) Readlink(rel string) (string, error) {
	at, err := p.openLower(rel)
	if err != nil {
		return "", err
	}
	root, subRel := at.root, at.rel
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

func (p *gitAwareLowerProvider) ListXattr(rel string) (map[string][]byte, error) {
	// Private Git metadata stays out of worker changes and landing.
	if layeredfs.IsGitMetadataPath(rel) {
		return nil, nil
	}
	return layeredfs.LowerXattrs(p.trunkDir, rel)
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
	rel = filepath.ToSlash(filepath.Clean(rel))
	rel = strings.TrimPrefix(rel, "./")
	if rel == "" || rel == "/" {
		return "."
	}
	return rel
}

func registerSeedBaseIfCore(
	core *layeredfs.Core,
	rel string,
	kind layeredfs.EntryKind,
	mode fs.FileMode,
	size int64,
	mtime time.Time,
	sha, linkTarget string,
) error {
	if core == nil {
		return nil
	}
	return core.RegisterSeedBase(layeredfs.BaseCapture{
		Path:       layeredfs.QualifiedPath{RootID: projectroot.SingleRootID, Rel: rel},
		Layer:      layeredfs.LayerTrunk,
		Kind:       kind,
		Mode:       mode,
		Size:       size,
		ModTime:    mtime,
		SHA256:     sha,
		LinkTarget: linkTarget,
	})
}

func copyAndHashWorkingFile(src, dst string, mode fs.FileMode) (string, error) {
	in, err := gitrepo.File(src).Open()
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	perm := mode.Perm()
	if perm == 0 {
		perm = 0o644
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm|0o200)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(out, h), in)
	closeErr := out.Close()
	if copyErr != nil {
		return "", copyErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
