package sessions

import (
	"io/fs"
	"os"
	"strings"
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

func checkedChildDir(parent *os.Root, seg string, hook func(stage, segment string)) (fs.FileInfo, error) {
	if seg == "" || seg == "." || seg == ".." || seg == ".git" || strings.ContainsAny(seg, "/\x00") {
		return nil, errCredentialIdentityMismatch
	}
	info, err := parent.Lstat(seg)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, errCredentialIdentityMismatch
	}
	if hook != nil {
		hook("before_open_directory", seg)
	}
	return info, nil
}

func openWalkDirectory(parent *os.Root, handle *os.File, name string, hook func(string, string)) (walkDirectory, error) {
	d := walkDirectory{parent: parent, name: name}
	if handle == nil {
		root, info, err := openChildDirForWalk(parent, name, hook)
		d.root, d.info = root, info
		return d, err
	}
	expected, err := checkedChildDir(parent, name, hook)
	if err != nil {
		return walkDirectory{}, err
	}
	listing, err := openChildListing(handle, name)
	if err != nil {
		return walkDirectory{}, err
	}
	d.listing, d.info, err = verifyWalkListing(listing, expected)
	return d, err
}
