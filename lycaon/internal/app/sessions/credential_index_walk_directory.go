package sessions

import (
	"io/fs"
	"os"
	"strings"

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
