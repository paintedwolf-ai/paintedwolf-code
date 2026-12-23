package sessions

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

// A scan target borrows its root. A descended directory owns its root,
// if needed, and its listing. Ordinary leaf directories only need a listing.
type walkDirectory struct {
	parent  *os.Root
	name    string
	info    fs.FileInfo
	root    *os.Root
	listing *os.File
}

func (d *walkDirectory) closeListing() {
	if d.listing != nil {
		_ = d.listing.Close()
		d.listing = nil
	}
}

func (d *walkDirectory) close() {
	d.closeListing()
	if d.parent != nil && d.root != nil {
		_ = d.root.Close()
	}
}

// A listing may name a directory that has since been replaced. Recheck
// identity before classifying private entries, reading files or descending.
func (d *walkDirectory) ensureRoot() error {
	if d.root != nil {
		return nil
	}
	child, info, err := openVerifiedChildDir(d.parent, d.name)
	if err != nil {
		return err
	}
	if !os.SameFile(info, d.info) {
		_ = child.Close()
		return errCredentialIdentityMismatch
	}
	d.root = child
	return nil
}

func checkedChildDir(parent *os.Root, seg string) (fs.FileInfo, error) {
	if seg == "" || seg == "." || seg == ".." || layeredfs.IsGitMetadataPath(seg) || strings.ContainsAny(seg, "/\x00") {
		return nil, errCredentialIdentityMismatch
	}
	info, err := parent.Lstat(seg)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, errCredentialIdentityMismatch
	}
	return info, nil
}

// openWalkDirectory checks a child's identity, then opens its root or, under
// a parent listing handle, only its listing. Callers verify the opened
// directory against the checked identity before use.
func (s credentialScanner) openWalkDirectory(parent *os.Root, handle *os.File, name string) (walkDirectory, error) {
	d := walkDirectory{parent: parent, name: name}
	expected, err := checkedChildDir(parent, name)
	if err != nil {
		return walkDirectory{}, err
	}
	root, listing, err := s.fs.openChild(parent, handle, name)
	if err != nil {
		return walkDirectory{}, err
	}
	if root != nil {
		d.root, d.info = root, expected
		return d, nil
	}
	d.listing, d.info, err = verifyWalkListing(listing, expected)
	return d, err
}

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
	readFile func(rel string, parent *os.Root, name string, expect fs.FileInfo) (credentialRead, error)
	// openAnchor pins a root directory for later anchored access.
	openAnchor func(capacity anchorCapacity, path string) (*pinnedRootAnchor, error)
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
		readFile: func(_ string, parent *os.Root, name string, expect fs.FileInfo) (credentialRead, error) {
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

// credentialRead is one file's bytes with what the platform said about the
// file just before they were read.
type credentialRead struct {
	raw   []byte
	info  fs.FileInfo
	floor fspath.ChangeFloor
}

func readAnchoredRegularFile(parent *os.Root, name string, expect fs.FileInfo) (credentialRead, error) {
	file, err := openAnchoredRegularFile(parent, name)
	if err != nil {
		return credentialRead{}, err
	}
	defer func() { _ = file.Close() }()
	read := credentialRead{floor: fspath.FileChangeFloor(file)}
	read.info, err = file.Stat()
	if err != nil {
		return credentialRead{}, err
	}
	if !read.info.Mode().IsRegular() || !os.SameFile(expect, read.info) {
		return credentialRead{}, errCredentialIdentityMismatch
	}
	if read.info.Size() > credentialFileBytes {
		return read, errCredentialFileOversize
	}
	read.raw, err = io.ReadAll(io.LimitReader(file, credentialFileBytes+1))
	if err != nil {
		return credentialRead{}, err
	}
	if len(read.raw) > credentialFileBytes {
		read.raw = nil
		return read, errCredentialFileOversize
	}
	return read, nil
}
