package fseffect

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
)

// exactReadRelative validates representation without collapsing components.
// The contained descriptor walk handles dot/dotdot after resolving symlinks.
func exactReadRelative(rel string) (string, error) {
	if rel == "" {
		return ".", nil
	}
	if filepath.IsAbs(rel) || strings.IndexByte(rel, 0) >= 0 {
		return "", fmt.Errorf("%w: exact relative read required", ErrInvalidPath)
	}
	return rel, nil
}

// OpenReadChild opens one name under a held directory without following a link.
// A rename may change which version is opened, so inspect only the returned file.
func OpenReadChild(parent *os.Root, name string) (*os.File, error) {
	if !fspath.DirectChild(name) {
		return nil, ErrInvalidPath
	}
	dir, err := parent.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	return openReadChild(dir, name)
}

// OpenRegularChild requires the file seen in the listing, even across a rename.
func OpenRegularChild(parent *os.Root, name string, observed os.FileInfo) (*os.File, error) {
	if observed == nil || !observed.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}
	f, err := OpenReadChild(parent, name)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || !os.SameFile(observed, info)) {
		err = ErrPredicateChanged
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
