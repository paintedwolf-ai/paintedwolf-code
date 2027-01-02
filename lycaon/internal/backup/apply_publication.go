package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fssync"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// walkFolders visits every name from below root down to leaf. info is nil for a
// missing name. Only top-down can a file or a link in place of an upper folder
// be told from an error: a look below it fails or leaves the root.
func walkFolders(root, leaf string, visit func(path string, info os.FileInfo) error) error {
	root = filepath.Clean(root)
	rel, err := filepath.Rel(root, filepath.Clean(leaf))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("directory %s is outside restore root %s", leaf, root)
	}
	if rel == "." {
		return nil
	}
	current := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err != nil {
			info = nil
		}
		if err := visit(current, info); err != nil {
			return err
		}
	}
	return nil
}

func ensureDirectoryPath(root, leaf string) error {
	return walkFolders(root, leaf, func(current string, info os.FileInfo) error {
		if info != nil && info.IsDir() {
			if info.Mode().Perm()&0o700 != 0o700 {
				return os.Chmod(current, info.Mode().Perm()|0o700)
			}
			return nil
		}
		if info != nil {
			if err := os.RemoveAll(current); err != nil {
				return err
			}
		}
		if err := os.Mkdir(current, 0o700); err != nil {
			return err
		}
		return syncDirectory(filepath.Dir(current))
	})
}

// clearSQLiteSidecars removes journals beside an installed database.
func clearSQLiteSidecars(dest string, mainStore bool) error {
	if !mainStore && !strings.HasSuffix(strings.ToLower(filepath.Base(dest)), ".db") {
		return nil
	}
	if err := db.RemoveStoreSidecars(dest); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(dest))
}

// installFileAtomic installs the entry and syncs directories through the restore root.
func installFileAtomic(ctx context.Context, root, src, dest string, entry PendingFile) error {
	if entry.Kind == fileKindSymlink {
		return installSymlinkAtomic(root, src, dest, entry.RelPath)
	}
	tmp := filepath.Join(filepath.Dir(dest), ".restore-file-"+uuid.NewString())
	defer func() { _ = os.Remove(tmp) }()
	if _, err := copySnapshotRegular(ctx, archiveSource{path: src, mode: os.FileMode(entry.Mode)}, tmp); err != nil {
		return fmt.Errorf("copy staged file: %w", err)
	}
	tempRel, err := filepath.Rel(root, tmp)
	if err != nil {
		return err
	}
	destRel, err := filepath.Rel(root, dest)
	if err != nil {
		return err
	}
	if err := fseffect.Rename(root, tempRel, destRel); err != nil {
		return fmt.Errorf("install staged file: %w", err)
	}

	return syncDirectoryTree(root, filepath.Dir(dest))
}

const maxSymlinkResolutionHops = 40

// readSymlinkTargetBounded reads a staged symlink target from an open regular
// file handle, enforcing maxSymlinkTargetBytes on the handle itself.
func readSymlinkTargetBounded(path, rel string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open staged symlink %s: %w", rel, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat staged symlink %s: %w", rel, err)
	}
	if !info.Mode().IsRegular() {
		return nil, &InvalidError{Detail: fmt.Sprintf("staged symlink %s is not a regular file", rel)}
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxSymlinkTargetBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read staged symlink %s: %w", rel, err)
	}
	if int64(len(raw)) > maxSymlinkTargetBytes {
		return nil, &InvalidError{Detail: fmt.Sprintf("symlink target for %s exceeds size limit", rel)}
	}
	return raw, nil
}

// storedLinkTarget computes the link target bytes stored for rel on disk and
// checks them with validateSymlinkTarget so ordinary backups and recovery
// copies store and digest the exact same restorable bytes. Clean absolute links
// inside their own retained tree are rewritten to relative links so the tree
// stays relocatable; links inside a retained tree pointing outside are kept as
// target text and never followed or written through.
func storedLinkTarget(root, rel, path string) (string, error) {
	target, err := os.Readlink(path)
	if err != nil {
		return "", err
	}
	if filepath.IsAbs(target) && filepath.Clean(target) == target {
		if tree := retainedTreeRoot(rel); tree != "" {
			treeDiskRoot := path
			for range strings.Count(rel[len(tree):], "/") {
				treeDiskRoot = filepath.Dir(treeDiskRoot)
			}
			if pathWithinRoot(treeDiskRoot, target) {
				relTarget, relErr := filepath.Rel(filepath.Dir(path), target)
				if relErr != nil {
					return "", relErr
				}
				target = filepath.ToSlash(relTarget)
			}
		}
	}
	if err := validateSymlinkTarget(root, rel, []byte(target)); err != nil {
		return "", err
	}
	return target, nil
}

func validateSymlinkTarget(root, rel string, raw []byte) error {
	if len(raw) == 0 || int64(len(raw)) > maxSymlinkTargetBytes || bytes.IndexByte(raw, 0) >= 0 {
		return &InvalidError{Detail: fmt.Sprintf("symlink target for %s is invalid", rel)}
	}
	// Links inside a retained worker tree (working tree or comparison copy) are
	// project data stored as target text and restored via os.Symlink + atomic
	// rename; manifest path-conflict checks and ensureDirectoryPath ensure
	// nothing is ever written through them.
	if retainedTreeRoot(rel) != "" {
		return nil
	}
	target := string(raw)
	if filepath.IsAbs(target) || filepath.VolumeName(target) != "" || strings.HasPrefix(target, "/") || strings.HasPrefix(target, `\`) {
		return &InvalidError{Detail: fmt.Sprintf("symlink target for %s must be relative", rel)}
	}
	if sandbox.HasParentTraversal(target) {
		return &InvalidError{Detail: fmt.Sprintf("symlink target for %s must not contain parent traversal", rel)}
	}
	resolvedRel := filepath.ToSlash(filepath.Clean(filepath.Join(filepath.Dir(filepath.FromSlash(rel)), filepath.FromSlash(target))))
	if resolvedRel == ".." || strings.HasPrefix(resolvedRel, "../") || filepath.IsAbs(resolvedRel) {
		return &InvalidError{Detail: fmt.Sprintf("symlink target for %s escapes restore root", rel)}
	}
	cleanRoot := filepath.Clean(root)
	realRoot, err := filepath.EvalSymlinks(cleanRoot)
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("resolve restore root for %s: %w", rel, err)
		}
		realRoot = cleanRoot
	}
	if _, err := joinUnder(realRoot, resolvedRel); err != nil {
		return &InvalidError{Detail: fmt.Sprintf("symlink target for %s escapes restore root", rel)}
	}
	if err := verifyResolvedPathUnderRoot(realRoot, resolvedRel, rel); err != nil {
		return err
	}
	return nil
}

// validateNoPathPrefixConflicts ensures no entry is an ancestor of another
// entry, preventing restore from writing beneath a file or symlink entry.
func validateNoPathPrefixConflicts(paths map[string]struct{}) error {
	for rel := range paths {
		for i := strings.IndexByte(rel, '/'); i >= 0; {
			if _, conflict := paths[rel[:i]]; conflict {
				return &InvalidError{Detail: fmt.Sprintf("conflicting file and directory path: %s", rel[:i])}
			}
			next := strings.IndexByte(rel[i+1:], '/')
			if next < 0 {
				break
			}
			i += 1 + next
		}
	}
	return nil
}

// verifyResolvedPathUnderRoot walks resolvedRel component by component beneath
// realRoot, following any existing intermediate symlinks (including dangling
// ones) to prove final-root confinement while allowing missing destinations.
func verifyResolvedPathUnderRoot(realRoot, resolvedRel, entryRel string) error {
	pending := splitSlashComponents(resolvedRel)
	current := realRoot
	hops := 0
	for len(pending) > 0 {
		part := pending[0]
		pending = pending[1:]
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if current == realRoot {
				return &InvalidError{Detail: fmt.Sprintf("symlink target for %s resolves outside restore root", entryRel)}
			}
			parent := filepath.Dir(current)
			if !pathWithinRoot(realRoot, parent) {
				return &InvalidError{Detail: fmt.Sprintf("symlink target for %s resolves outside restore root", entryRel)}
			}
			current = parent
			continue
		}
		next := filepath.Join(current, part)
		if !pathWithinRoot(realRoot, next) {
			return &InvalidError{Detail: fmt.Sprintf("symlink target for %s resolves outside restore root", entryRel)}
		}
		info, err := os.Lstat(next)
		if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
			// Remaining components do not exist on disk yet (or lie under a
			// non-directory file that restore will replace); conservatively
			// decline any remaining parent traversal.
			for _, rest := range pending {
				if rest == ".." {
					return &InvalidError{Detail: fmt.Sprintf("symlink target for %s resolves outside restore root", entryRel)}
				}
			}
			return nil
		}
		if err != nil {
			return &InvalidError{Detail: fmt.Sprintf("symlink target for %s could not be verified: %v", entryRel, err)}
		}
		if info.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkResolutionHops {
				return &InvalidError{Detail: fmt.Sprintf("symlink target for %s exceeds resolution limit", entryRel)}
			}
			linkDest, err := os.Readlink(next)
			if err != nil {
				return &InvalidError{Detail: fmt.Sprintf("symlink target for %s could not read intermediate link: %v", entryRel, err)}
			}
			// Preserve raw link component order without lexical Clean/Join so
			// patterns like "alias/.." follow "alias" before applying "..",
			// matching kernel path resolution.
			destSlash := filepath.ToSlash(linkDest)
			if filepath.IsAbs(linkDest) || strings.HasPrefix(linkDest, "/") || strings.HasPrefix(linkDest, `\`) {
				rootSlash := strings.TrimSuffix(filepath.ToSlash(realRoot), "/")
				switch {
				case destSlash == rootSlash:
					current = realRoot
				case strings.HasPrefix(destSlash, rootSlash+"/"):
					current = realRoot
					expanded := splitSlashComponents(destSlash[len(rootSlash)+1:])
					pending = append(expanded, pending...)
				default:
					return &InvalidError{Detail: fmt.Sprintf("symlink target for %s resolves outside restore root via %s", entryRel, next)}
				}
			} else {
				expanded := splitSlashComponents(destSlash)
				pending = append(expanded, pending...)
			}
			continue
		}
		current = next
	}
	if !pathWithinRoot(realRoot, current) {
		return &InvalidError{Detail: fmt.Sprintf("symlink target for %s resolves outside restore root", entryRel)}
	}
	return nil
}

func splitSlashComponents(rel string) []string {
	if rel == "" || rel == "." {
		return nil
	}
	return strings.Split(rel, "/")
}

func pathWithinRoot(realRoot, candidate string) bool {
	rel, err := filepath.Rel(realRoot, filepath.Clean(candidate))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func installSymlinkAtomic(root, src, dest, rel string) error {
	raw, err := readSymlinkTargetBounded(src, rel)
	if err != nil {
		return err
	}
	if err := validateSymlinkTarget(root, rel, raw); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return fmt.Errorf("mkdir symlink destination: %w", err)
	}
	tmpRel := filepath.ToSlash(filepath.Join(filepath.Dir(rel), ".restore-link-"+uuid.NewString()))
	tmp, err := joinUnder(root, tmpRel)
	if err != nil {
		return err
	}
	if err := os.Symlink(string(raw), tmp); err != nil {
		return fmt.Errorf("stage symlink: %w", err)
	}
	defer func() { _ = os.Remove(tmp) }()
	if err := fseffect.Rename(root, filepath.FromSlash(tmpRel), filepath.FromSlash(rel)); err != nil {
		return fmt.Errorf("install staged symlink: %w", err)
	}
	return syncDirectoryTree(root, filepath.Dir(dest))
}

func installedDigest(path, kind string) (string, int64, error) {
	if kind == fileKindSymlink {
		target, err := os.Readlink(path)
		if err != nil {
			return "", 0, err
		}
		return sha256Hex([]byte(target)), int64(len(target)), nil
	}
	return sha256File(path)
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return fssync.File(dir)
}

func syncDirectoryTree(root, leaf string) error {
	root = filepath.Clean(root)
	current := filepath.Clean(leaf)
	rel, err := filepath.Rel(root, current)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("directory %s is outside restore root %s", leaf, root)
	}
	for {
		if err := syncDirectory(current); err != nil {
			return err
		}
		if current == root {
			return nil
		}
		parent := filepath.Dir(current)
		if parent == current {
			return fmt.Errorf("directory %s is outside restore root %s", leaf, root)
		}
		rel, err := filepath.Rel(root, parent)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("directory %s is outside restore root %s", leaf, root)
		}
		current = parent
	}
}
