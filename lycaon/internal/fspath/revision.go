package fspath

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// maxHashedRevision bounds the bytes a revision reads. A larger file is
// identified by its allocation, size and change time.
const maxHashedRevision = 8 << 20

// Revisions of what holds no content of its own.
const (
	FolderRevision = "folder"
	AbsentRevision = "absent"
)

// ContentRevision is the revision of a regular file with the given SHA-256.
func ContentRevision(sha string) string { return "sha256:" + sha }

// Revision identifies what an entry holds now, without following a final link.
// Two equal revisions of one path mean the entry did not change in between.
func Revision(path string) string {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return AbsentRevision
	}
	if err != nil {
		return "unreadable"
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, _ := os.Readlink(path)
		return "link:" + target
	}
	if info.IsDir() {
		return FolderRevision
	}
	if info.Mode().IsRegular() && info.Size() <= maxHashedRevision {
		if sha, ok := hashFile(path, info); ok {
			return ContentRevision(sha)
		}
	}
	seen := ObserveFile(info)
	return fmt.Sprintf("entry:%s:%d:%d:%d:%d", info.Mode().Type(), seen.Identity.Device, seen.Identity.Inode, info.Size(), seen.Changed)
}

func hashFile(path string, want os.FileInfo) (string, bool) {
	file, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer func() { _ = file.Close() }()
	if got, err := file.Stat(); err != nil || !os.SameFile(want, got) {
		return "", false
	}
	h := sha256.New()
	if n, err := io.Copy(h, io.LimitReader(file, maxHashedRevision+1)); err != nil || n > maxHashedRevision {
		return "", false
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

// EntryPath is the physical path of the entry itself: its folder is resolved,
// a final link is not.
func EntryPath(path string) string {
	dir := CanonicalPath(filepath.Dir(path))
	if dir == "" {
		return path
	}
	return filepath.Join(dir, filepath.Base(path))
}
