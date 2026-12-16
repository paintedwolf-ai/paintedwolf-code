package sessions

import (
	"errors"
	"io"
	"io/fs"
	"os"

	"github.com/lycaon/lycaon/internal/fspath"
)

var errCredentialFileOversize = errors.New("credential file exceeds the read limit")

// credentialWalkFS holds the filesystem operations whose results the anchored
// walk checks against earlier observations. The index uses the real
// operations; tests wrap them to change the tree between a check and its use.
type credentialWalkFS struct {
	// lstat stats rel component by component beneath root without following links.
	lstat func(root *os.Root, rel string) (fs.FileInfo, error)
	// lstatPath stats an absolute path without following a final link; a
	// watch is seeded by path only once it still names the open directory.
	lstatPath func(path string) (fs.FileInfo, error)
	// openChild opens a child directory whose Lstat identity was just checked:
	// its root when handle is nil, otherwise only its listing beneath handle.
	openChild func(parent *os.Root, handle *os.File, name string) (*os.Root, *os.File, error)
	// readDir reads the next entries of the listing of the directory at rel.
	readDir func(rel string, listing *os.File, n int) ([]fs.DirEntry, error)
	// readFile reads the regular file name, at rel, beneath parent. It must
	// still be the file expect describes, and is read up to credentialFileBytes.
	readFile func(rel string, parent *os.Root, name string, expect fs.FileInfo) ([]byte, fs.FileInfo, error)
	// openAnchor pins a root directory for later anchored access.
	openAnchor func(path string) *pinnedRootAnchor
	// probe proves that structural changes beneath a pinned root touched no
	// credential path.
	probe func(rootPath string, anchor *pinnedRootAnchor, relPaths []string) bool
}

func osCredentialWalkFS() credentialWalkFS {
	return credentialWalkFS{
		lstat:     anchoredLstatByComponents,
		lstatPath: os.Lstat,
		openChild: openCheckedChild,
		readDir:   func(_ string, listing *os.File, n int) ([]fs.DirEntry, error) { return listing.ReadDir(n) },
		readFile: func(_ string, parent *os.Root, name string, expect fs.FileInfo) ([]byte, fs.FileInfo, error) {
			return readAnchoredRegularFile(parent, name, expect)
		},
		openAnchor: openPinnedRootAnchor,
		probe:      verifyStructuralIrrelevant,
	}
}

func openCheckedChild(parent *os.Root, handle *os.File, name string) (*os.Root, *os.File, error) {
	if handle == nil {
		root, err := parent.OpenRoot(fspath.DirectoryRootPath(name))
		return root, nil, err
	}
	listing, err := openChildListing(handle, name)
	return nil, listing, err
}

func readAnchoredRegularFile(parent *os.Root, name string, expect fs.FileInfo) ([]byte, fs.FileInfo, error) {
	file, err := openAnchoredRegularFile(parent, name)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(expect, info) {
		return nil, nil, errCredentialIdentityMismatch
	}
	if info.Size() > credentialFileBytes {
		return nil, info, errCredentialFileOversize
	}
	raw, err := io.ReadAll(io.LimitReader(file, credentialFileBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(raw) > credentialFileBytes {
		return nil, info, errCredentialFileOversize
	}
	return raw, info, nil
}
