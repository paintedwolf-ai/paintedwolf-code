package sqlconn

import (
	"errors"
	"net/url"
	"path/filepath"
	"strings"
)

// FileURI encodes only host-private workspace images and their ledger.
// Keep the native path for all filesystem operations, including sidecar checks.
func FileURI(path string) (url.URL, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.IndexByte(path, 0) >= 0 {
		return url.URL{}, errors.New("invalid private database location")
	}
	if filepath.Separator == '\\' {
		drive, extended := strings.CutPrefix(path, `\\?\`)
		if !localDriveFile(drive) {
			return url.URL{}, errors.New("invalid private database drive path")
		}
		// SQLite's Windows VFS removes the URI slash before a drive or
		// verbatim prefix. A verbatim path must retain native separators,
		// including the literal backslashes around the escaped question mark.
		if !extended {
			path = filepath.ToSlash(path)
		}
		path = "/" + path
	}
	return url.URL{Scheme: "file", Path: path}, nil
}

func localDriveFile(path string) bool {
	if len(path) < 4 || path[1:3] != `:\` || !(path[0] >= 'a' && path[0] <= 'z' || path[0] >= 'A' && path[0] <= 'Z') {
		return false
	}
	relative := path[3:]
	// IsLocal excludes reserved devices and alternate data streams.
	// Win32 also aliases trailing spaces and dots on ordinary paths.
	if !filepath.IsLocal(relative) {
		return false
	}
	for part := range strings.SplitSeq(relative, `\`) {
		if strings.HasSuffix(part, " ") || strings.HasSuffix(part, ".") {
			return false
		}
	}
	return true
}
